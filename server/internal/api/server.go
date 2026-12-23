package api

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/50521136/aegis-dns/server/internal/api/webdist"
	"github.com/50521136/aegis-dns/server/internal/auth"
	"github.com/50521136/aegis-dns/server/internal/certmgr"
	"github.com/50521136/aegis-dns/server/internal/config"
	"github.com/50521136/aegis-dns/server/internal/coord"
	"github.com/50521136/aegis-dns/server/internal/store"
	"github.com/50521136/aegis-dns/server/internal/subsub"
	"github.com/50521136/aegis-dns/server/internal/version"
)

// Server 是 apid 的 HTTP 服务。
type Server struct {
	cfg    *config.Config
	store  *store.Store
	coord  *coord.Coordinator
	subs   *subsub.Manager
	tokens *auth.TokenService
	certs  *certmgr.Manager
	log    *slog.Logger

	startedAt time.Time
	ipLimiter *ipLimiter

	// diagnoser 是 AI 诊断 worker（未启用时为 nil）。
	// 用 interface 而不是具体类型：worker 的构造依赖设置，
	// 而设置可以在运行期改，需要能整体替换。
	diagnoser diagnoserIface
	// secretBox 负责加解密模型 Key（密钥来自 .env）。
	secretBox        *secretBox
	upstreamMonitor  upstreamMonitor
	upstreamListenMu sync.RWMutex

	httpSrv  *http.Server
	tlsSrv   *http.Server
	staticFS fs.FS
}

// New 创建 API 服务。
func New(
	cfg *config.Config,
	st *store.Store,
	cd *coord.Coordinator,
	subs *subsub.Manager,
	certs *certmgr.Manager,
	log *slog.Logger,
) *Server {
	s := &Server{
		cfg:       cfg,
		store:     st,
		coord:     cd,
		subs:      subs,
		tokens:    auth.NewTokenService(cfg.API.JWTSecret, "aegis-dns"),
		certs:     certs,
		log:       log,
		startedAt: time.Now(),
		ipLimiter: newIPLimiter(600, 120),
	}
	if sub, err := webdist.FS(); err == nil {
		s.staticFS = sub
	} else {
		log.Warn("前端静态资源不可用，/ 将返回提示页", "err", err)
	}
	// 密钥盒：模型 API Key 的加密存储依赖它。拿不到就降级为「不可存 Key」，
	// 不影响其它功能 —— 用户仍可手工填 Key 到 .env 之外的地方。
	if sb, err := newSecretBox(log); err == nil {
		s.secretBox = sb
	} else {
		log.Warn("AI 诊断的密钥加密器初始化失败，模型 Key 将无法保存", "err", err)
	}
	return s
}

// Handler 构建路由。
func (s *Server) Handler() http.Handler {
	r := chi.NewRouter()

	// 中间件链顺序见文档 9.9：Recover 必须最外层，
	// 否则内层中间件自己的 panic 无人接管。
	r.Use(s.middlewareRecover)
	r.Use(s.middlewareRequestID)
	// 紧跟 requestID：必须比 rateLimit / 认证更外层，否则 429、401
	// 这些早期返回的响应拿不到 no-store，仍可能被 CDN 缓存。
	r.Use(s.middlewareNoStore)
	// 压缩放在 logger 之前（更外层）：日志里记的是压缩前体积，
	// 排查「响应为什么这么大」时那个数字才有意义。
	r.Use(s.middlewareCompress)
	r.Use(s.middlewareLogger)
	r.Use(s.middlewareCORS)
	r.Use(s.middlewareRateLimit)

	r.Route("/api/v1", func(r chi.Router) {
		// --- 公开接口 ---
		r.Get("/healthz", s.handleHealthz)
		r.Get("/readyz", s.handleReadyz)
		r.Get("/version", s.handleVersion)
		r.Get("/docs", s.handleDocs)

		// 首页用的公开统计（无需认证，只含聚合数字）
		r.Get("/public/stats", s.handlePublicStats)
		// 登录/注册页需要的公开配置（是否要邀请码、是否要邮箱验证）
		r.Get("/public/config", s.handlePublicConfig)

		r.Route("/auth", func(r chi.Router) {
			r.Post("/register", s.handleRegister)
			r.Post("/login", s.handleLogin)
			r.Post("/refresh", s.handleRefresh)
			r.Post("/logout", s.handleLogout)
			// 邮箱验证码：注册验证与找回密码共用
			r.Post("/email/send-code", s.handleSendEmailCode)
			r.Post("/forgot-password", s.handleForgotPassword)
		})

		// --- 需要认证 ---
		r.Group(func(r chi.Router) {
			r.Use(s.middlewareAuth)

			r.Get("/me", s.handleMe)
			r.Get("/me/android-app", s.handleAndroidAppPreview)
			r.Post("/me/android-app", s.handleAndroidAppUse)
			r.Get("/me/android-app/claim", s.handleAndroidAppUse)
			r.Post("/me/android-app/claim", s.handleAndroidAppClaim)
			r.Get("/me/preferences", s.handleGetPreferences)
			r.Put("/me/preferences", s.handleUpdatePreferences)

			// 用户反馈（误杀申诉）。管理员在 /admin/feedback 处理。
			r.Post("/feedback", s.handleCreateFeedback)
			r.Get("/feedback", s.handleListMyFeedback)
			// 追问追加到同一条时间线，而不是再提交一条新反馈。
			r.Post("/feedback/{id}/reply", s.handleReplyMyFeedback)
			// 把这条反馈标记为「我已看过回复」（用户端红点用）。
			r.Post("/feedback/{id}/read", s.handleMarkFeedbackRead)

			// 站内通知（订阅被收录、签到奖励、反馈处理结果）。
			r.Get("/notifications", s.handleListMyNotifications)
			r.Post("/notifications/read-all", s.handleMarkAllNotificationsRead)
			r.Post("/notifications/{id}/read", s.handleMarkNotificationRead)
			r.Delete("/notifications/{id}", s.handleDeleteNotification)
			// 导航红点：一次返回通知与反馈两边的未读数。
			r.Get("/unread-counts", s.handleUnreadCounts)
			r.Put("/me/password", s.handleChangePassword)
			r.Get("/me/dns-config", s.handleDNSConfig)
			// 全局层规模：规则/订阅页据此提示「管理员已内置，一般无需自己添加」。
			r.Get("/me/global-layer", s.handleMyGlobalLayer)
			// iOS / macOS 的加密 DNS 描述文件，系统级批量下发用
			r.Get("/me/mobileconfig", s.handleMobileConfig)
			r.Post("/me/reset-client-id", s.handleResetMyClientID)
			// 更换邮箱的验证码必须带登录态：服务端要知道「谁在换」。
			// 之前前端直接调 /auth/email/send-code，而那是公开路由，
			// currentUser 永远为空，所以永远返回「请先登录」。
			r.Post("/me/email/send-code", s.handleSendEmailCode)
			// 用户自助清除自己的解析缓存（只清自己的，不影响其他租户）
			r.Post("/me/cache/flush", s.handleFlushMyCache)
			// 自定义 client_id：每个用户只有一次机会，之后只能找管理员
			r.Post("/me/client-id", s.handleSetMyClientID)
			r.Get("/me/export", s.handleExport)
			// 会员档位、配额与邀请战绩
			r.Get("/me/membership", s.handleMyMembership)
			// 每日签到
			r.Get("/me/checkin", s.handleGetCheckin)
			r.Post("/me/checkin", s.handleCheckin)
			// 更换邮箱：必须登录 + 新邮箱验证码。
			// 之前误挂在 /auth 组下变成了 /auth/me/email，正常路径 404。
			r.Post("/me/email", s.handleChangeEmail)
			// 用户自建邀请码与分享链接
			r.Get("/me/invite-codes", s.handleMyInviteCodes)
			r.Post("/me/invite-codes", s.handleCreateMyInviteCode)
			r.Delete("/me/invite-codes/{code}", s.handleDeleteMyInviteCode)
			// 公告：列表带未读数，已读与「不再弹出」分开记
			r.Get("/me/announcements", s.handleMyAnnouncements)
			r.Post("/me/announcements/{id}/read", s.handleReadAnnouncement)
			r.Post("/me/announcements/{id}/dismiss", s.handleDismissAnnouncement)
			r.Post("/me/import", s.handleImport)
			r.Get("/me/tokens", s.handleListTokens)
			r.Post("/me/tokens", s.handleCreateToken)
			r.Delete("/me/tokens/{id}", s.handleDeleteToken)
			r.Get("/me/ips", s.handleListMyIPs)
			r.Post("/me/ips", s.handleAddMyIP)
			r.Delete("/me/ips", s.handleDeleteMyIP)

			r.Get("/rules", s.handleListRules)
			r.Post("/rules", s.handleCreateRule)
			r.Post("/rules/import", s.handleImportRules)
			r.Post("/rules/validate", s.handleValidateRule)
			r.Delete("/rules", s.handleBulkDeleteRules)
			r.Put("/rules/{id}", s.handleUpdateRule)
			r.Delete("/rules/{id}", s.handleDeleteRule)

			r.Get("/subscriptions", s.handleListSubs)
			r.Post("/subscriptions", s.handleCreateSub)
			r.Get("/subscriptions/presets", s.handlePresets)
			// 填链接时的「全局订阅已存在」预检。
			//
			// 必须挂在**用户**路由上：提示的实际受众是普通用户，而它原来只在
			// /admin/ 下，普通用户调用直接 403、前端 catch 后静默不显示 ——
			// 等于这个提示只对管理员有效，普通用户永远收不到。
			r.Get("/subscriptions/global-lookup", s.handleGlobalSubByURL)
			r.Post("/subscriptions/refresh-all", s.handleRefreshAllSubs)
			r.Put("/subscriptions/{id}", s.handleUpdateSub)
			r.Delete("/subscriptions/{id}", s.handleDeleteSub)
			r.Post("/subscriptions/{id}/refresh", s.handleRefreshSub)

			r.Get("/stats/summary", s.handleStatsSummary)
			r.Get("/stats/timeseries", s.handleStatsTimeseries)
			r.Get("/stats/top", s.handleStatsTop)
			r.Get("/stats/querylog", s.handleQueryLog)
			r.Get("/stats/upstream-monitor", s.handleUserUpstreamMonitor)
			// 清空自己的日志视图：不删数据，只把起点推到当下，
			// 管理员那边的审计记录不受影响。
			// 注意：这一组路由都显式带 /me 前缀（和上面的 /me/cache/flush 一致），
			// 不是挂在 /me 子路由下。漏写前缀前端就会 404「接口不存在」。
			r.Post("/me/logs/clear", s.handleClearMyLogs)
			// 每日邮件日报的订阅开关（默认关闭，用户自己开）
			r.Put("/me/daily-report", s.handleSetDailyReport)
			// 立刻给自己发一封测试日报，用来确认 SMTP 与排版
			r.Post("/me/daily-report/test", s.handleTestDailyReport)

			r.Get("/update/check", s.handleUpdateCheck)

			// --- 管理员 ---
			r.Route("/admin", func(r chi.Router) {
				r.Use(s.middlewareAdmin)
				r.Get("/upstream-monitor", s.handleUpstreamMonitor)

				// 全局层：管理员在这里维护作用于所有用户的规则与订阅。
				r.Get("/rules", s.handleAdminListRules)
				r.Post("/rules", s.handleAdminCreateRule)
				r.Post("/rules/import", s.handleAdminImportRules)
				r.Delete("/rules", s.handleAdminBulkDeleteRules)
				r.Put("/rules/{id}", s.handleAdminUpdateRule)
				r.Delete("/rules/{id}", s.handleAdminDeleteRule)

				r.Get("/subscriptions", s.handleAdminListSubs)
				r.Post("/subscriptions", s.handleAdminCreateSub)
				r.Get("/subscriptions/presets", s.handlePresets)
				r.Post("/subscriptions/refresh-all", s.handleAdminRefreshAllSubs)
				// 全站重拉（含所有租户的用户订阅）。刷新单个用户订阅的管理员
				// 入口不存在（refreshSub 按当前用户查，跨租户必 404），只能整体来。
				r.Post("/subscriptions/refresh-all-tenants", s.handleAdminRefreshAllTenants)
				// 订阅链接重复检测：只读，报出内容等价的订阅分组。
				r.Get("/subscriptions/duplicates", s.handleAdminDuplicateSubs)
				r.Put("/subscriptions/{id}", s.handleAdminUpdateSub)
				r.Delete("/subscriptions/{id}", s.handleAdminDeleteSub)
				r.Post("/subscriptions/{id}/refresh", s.handleAdminRefreshSub)

				// 证书管理：上传 PEM + 状态查看。
				r.Get("/tls", s.handleAdminGetTLS)
				r.Post("/tls", s.handleAdminUploadTLS)

				// 反馈处理。
				r.Get("/feedback", s.handleAdminListFeedback)
				r.Put("/feedback/{id}", s.handleAdminReplyFeedback)

				r.Get("/users", s.handleAdminListUsers)
				r.Get("/users/{id}", s.handleAdminGetUser)
				// 单用户配额覆盖（0 = 跟随档位，-1 = 不限）
				r.Put("/users/{id}/quota", s.handleAdminSetUserQuota)
				// 会员种类（档位）管理
				r.Get("/tiers", s.handleListTiers)
				r.Post("/tiers", s.handleSaveTier)
				r.Put("/tiers/{id}", s.handleSaveTier)
				r.Delete("/tiers/{id}", s.handleDeleteTier)
				r.Put("/users/{id}/tier", s.handleSetUserTier)
				r.Put("/users/{id}", s.handleAdminUpdateUser)
				r.Delete("/users/{id}", s.handleAdminDeleteUser)
				r.Post("/users/bulk-delete", s.handleAdminBulkDeleteUsers)
				r.Post("/users/{id}/reset-client-id", s.handleAdminResetClientID)
				r.Post("/users/{id}/password", s.handleAdminSetPassword)
				// 管理员直接指定 client_id，不消耗用户那次自定义机会
				r.Post("/users/{id}/client-id", s.handleAdminSetClientID)
				// 上游连通性自测：DoH/DoT 配错时现象是「全部超时」，得能当场验
				r.Post("/settings/test-upstream", s.handleTestUpstream)
				// 出口代理实测：同时给代理与直连的结果，判断是代理问题还是配置问题
				r.Post("/settings/test-proxy", s.handleTestProxy)
				// AI 诊断：模型先给出「是否误杀 + 建议动作」，管理员一键采纳
				r.Post("/feedback/{id}/diagnose", s.handleAdminDiagnoseFeedback)
				r.Post("/feedback/{id}/apply", s.handleAdminApplyDiagnosis)
				// 管理员看过这条反馈（管理端红点用）。
				r.Post("/feedback/{id}/read", s.handleAdminMarkFeedbackRead)
				// 删除已结单的反馈（连带时间线）。
				r.Delete("/feedback/{id}", s.handleAdminDeleteFeedback)
				// 订阅自动收录：被 >= 3 人订阅的同一份内容转为全局规则。
				r.Get("/subscriptions/promotion/preview", s.handleAdminPromotionPreview)
				r.Post("/subscriptions/promotion/run", s.handleAdminRunPromotion)
				// 手动合并一组重复订阅（保留一条，其余删除）。
				r.Post("/subscriptions/merge", s.handleAdminMergeDuplicateSubs)
				// 按 URL 查这条内容是否已有全局订阅（用户添加前提示用）。
				r.Get("/subscriptions/global-lookup", s.handleGlobalSubByURL)
				r.Get("/ai/settings", s.handleAdminGetAISettings)
				r.Put("/ai/settings", s.handleAdminUpdateAISettings)
				// 用 1 次真实调用验证模型连通性，避免「保存了但一跑就失败」
				r.Post("/ai/test", s.handleAdminTestAI)
				// 拉取上游 /models，面板里直接选模型名
				r.Get("/ai/models", s.handleAdminListAIModels)
				// DoH 端口：先单独探测占用，确认可用再写入并重启 dnsd
				r.Get("/dns/ports", s.handleGetDNSPorts)
				r.Post("/dns/ports/check", s.handleCheckDNSPort)
				r.Put("/dns/ports", s.handleUpdateDNSPort)
				// 系统级备份：数据库 + 配置 + 证书打包下载
				r.Get("/backup", s.handleAdminBackup)

				// 邀请码与会员期
				r.Get("/invite-codes", s.handleListInviteCodes)
				r.Post("/invite-codes", s.handleCreateInviteCode)
				r.Patch("/invite-codes/{code}", s.handleUpdateInviteCode)
				r.Delete("/invite-codes/{code}", s.handleDeleteInviteCode)
				r.Post("/users/bulk/member", s.handleBulkSetMember)
				r.Post("/users/{id}/member", s.handleSetMember)
				r.Post("/users/{id}/member/revoke", s.handleRevokeMember)

				// 公告
				r.Get("/announcements", s.handleListAnnouncements)
				r.Post("/announcements", s.handleCreateAnnouncement)
				r.Post("/settings/test-email", s.handleTestEmail)
				r.Patch("/announcements/{id}", s.handleUpdateAnnouncement)
				r.Delete("/announcements/{id}", s.handleDeleteAnnouncement)
				r.Get("/users/usage", s.handleAdminUsersQuota)
				// 跨租户只读视图：用户自己加的规则与订阅。
				// /admin/rules 与 /admin/subscriptions 一直只覆盖全局层，
				// 用户侧的东西在后台完全看不到，出了事只能让用户自己截图。
				r.Get("/user-rules", s.handleAdminUserRules)
				r.Delete("/user-rules/{id}", s.handleAdminDeleteUserRule)
				r.Get("/user-subs", s.handleAdminUserSubs)
				r.Post("/maintenance/cleanup", s.handleAdminCleanup)
				r.Get("/settings", s.handleAdminGetSettings)
				r.Put("/settings", s.handleAdminUpdateSettings)
				r.Post("/snapshot/rebuild", s.handleAdminRebuildSnapshot)
				// 分流规则：手动刷新 + 预览解析结果
				r.Post("/split-rule/refresh", s.handleRefreshSplitRule)
				r.Get("/split-rule/preview", s.handlePreviewSplitRule)
				// 清除解析缓存：只发指令，真正清空发生在 dnsd 进程
				r.Post("/cache/flush", s.handleFlushCache)
				r.Get("/system", s.handleAdminSystem)
				r.Get("/android-app", s.handleAdminAndroidApp)
				r.Put("/android-app", s.handleAdminAndroidApp)
				r.Post("/update/apply", s.handleAdminApplyUpdate)
				r.Get("/audit", s.handleAdminAudit)

				// 管理员的全局统计与日志：普通用户只能看自己的，
				// 横向对比和全站排查必须走这里。
				// 全站汇总：管理员的「总览」用，与租户版同一套逻辑、uid 传空
				r.Get("/stats/summary", s.handleAdminStatsSummary)
				r.Get("/stats/timeseries", s.handleAdminStatsTimeseries)
				r.Get("/stats/top", s.handleAdminStatsTop)
				r.Get("/stats/users", s.handleAdminStatsUsers)
				r.Get("/stats/querylog", s.handleAdminQueryLog)
			})
		})
	})

	// APK 由部署者单独放在 data/android，不随管理进程的在线更新消失。
	r.Get("/downloads/{apk}", s.handleAndroidDownload)
	r.Head("/downloads/{apk}", s.handleAndroidDownload)

	// 其余路径交给内嵌前端（SPA）。
	r.NotFound(s.serveSPA)

	return r
}

// Run 启动 HTTP 与 HTTPS 监听。
//
// 两个监听都要起：HTTP 供本机/内网与反代使用，HTTPS（默认 :8443）
// 给面板用 —— 因为 443 已经被 dnsd 的 DoH 占用。
func (s *Server) Run(ctx context.Context) error {
	handler := s.Handler()

	s.httpSrv = &http.Server{
		Addr:              s.cfg.API.Listen,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		WriteTimeout:      6 * time.Minute,
	}

	// 按已保存的设置初始化出口代理（订阅拉取 + 在线更新）。
	s.ApplyProxyFromSettings(context.Background())

	// 按已保存的设置启动 AI 诊断 worker（未启用时是空操作）。
	if set, err := s.store.GetSettings(context.Background()); err == nil {
		s.rebuildDiagnoser(set)
	}

	errCh := make(chan error, 2)

	go func() {
		s.log.Info("API 已启动（HTTP）", "addr", s.cfg.API.Listen, "version", version.Version)
		if err := s.httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("HTTP 监听失败: %w", err)
		}
	}()

	if s.cfg.API.TLSListen != "" {
		if !s.certs.Available() {
			s.log.Warn("没有可用证书，跳过 HTTPS 面板监听", "addr", s.cfg.API.TLSListen)
		} else {
			tlsCfg := s.certs.TLSConfig()
			// 面板不需要 ALPN 的 dot 协议。
			tlsCfg.NextProtos = []string{"h2", "http/1.1"}
			s.tlsSrv = &http.Server{
				Addr:              s.cfg.API.TLSListen,
				Handler:           handler,
				TLSConfig:         tlsCfg,
				ReadHeaderTimeout: 10 * time.Second,
				IdleTimeout:       120 * time.Second,
				WriteTimeout:      6 * time.Minute,
			}
			go func() {
				s.log.Info("API 已启动（HTTPS 面板）", "addr", s.cfg.API.TLSListen)
				if err := s.tlsSrv.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
					errCh <- fmt.Errorf("HTTPS 监听失败: %w", err)
				}
			}()
		}
	}

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		var errs []error
		if s.httpSrv != nil {
			errs = append(errs, s.httpSrv.Shutdown(shutdownCtx))
		}
		if s.tlsSrv != nil {
			errs = append(errs, s.tlsSrv.Shutdown(shutdownCtx))
		}
		return errors.Join(errs...)
	case err := <-errCh:
		return err
	}
}

// serveSPA 提供内嵌前端。
//
// 单页应用的核心：任何未命中静态文件的路径都回落到 index.html，
// 否则用户刷新 /app/rules 会拿到 404（浏览器直接请求该路径，
// 服务端并不知道这是前端路由）。
func (s *Server) serveSPA(w http.ResponseWriter, r *http.Request) {
	// API 路径落到这里说明路由没匹配上，返回标准 404 而不是 HTML。
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeError(w, http.StatusNotFound, CodeNotFound, "接口不存在", nil)
		return
	}
	// 只处理 GET/HEAD。
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "方法不允许", http.StatusMethodNotAllowed)
		return
	}

	if s.staticFS == nil {
		s.writeNoFrontend(w)
		return
	}

	clean := path.Clean("/" + strings.TrimPrefix(r.URL.Path, "/"))
	rel := strings.TrimPrefix(clean, "/")

	// 命中真实文件就直接返回（带强缓存，因为文件名含内容哈希）。
	if rel != "" {
		if f, err := s.staticFS.Open(rel); err == nil {
			st, serr := f.Stat()
			f.Close()
			if serr == nil && !st.IsDir() {
				if strings.HasPrefix(rel, "assets/") {
					// 内容哈希命名的资源：一年不可变。
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				}
				http.FileServer(http.FS(s.staticFS)).ServeHTTP(w, r)
				return
			}
		}
	}

	// 看起来像静态资源的路径，找不到就必须 404，不能回落到 index.html。
	//
	// 回落会让浏览器拿到 200 + text/html 去当 .js/.css 执行，被 nosniff 挡掉，
	// 表现为**白屏且控制台安静** —— 没有 404、没有报错，最难查的那类故障。
	// 典型案例：前端 base 配成相对路径 './' 时，深层路由 /app/rules 下的
	// ./assets/index-xxx.js 会被解析成 /app/assets/index-xxx.js，正好落进这里。
	// 返回 404 能把这类问题立刻暴露出来。
	if isAssetLikePath(rel) {
		http.Error(w, "静态资源不存在", http.StatusNotFound)
		return
	}

	// 回落 index.html。必须 no-cache，否则用户会一直拿到旧版本引用的
	// 已删除 chunk，表现为白屏。
	data, err := fs.ReadFile(s.staticFS, "index.html")
	if err != nil {
		s.writeNoFrontend(w)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	setHTMLSecurityHeaders(w)
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

// assetExts 是「静态资源」的常见扩展名。
//
// 用于区分「前端路由」与「资源请求」：两者都是未命中文件的路径，
// 但前者该回落 index.html，后者该 404。
var assetExts = map[string]bool{
	".js": true, ".mjs": true, ".cjs": true, ".css": true, ".map": true,
	".json": true, ".txt": true, ".xml": true, ".webmanifest": true,
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".svg": true,
	".webp": true, ".avif": true, ".ico": true, ".bmp": true,
	".woff": true, ".woff2": true, ".ttf": true, ".otf": true, ".eot": true,
	".apk": true, ".wasm": true, ".mp4": true, ".webm": true, ".mp3": true,
}

// isAssetLikePath 判断路径是否看起来像静态资源。
//
// 前端路由里不会出现带扩展名的段，所以「最后一段含 .xxx 且是已知资源后缀」
// 就足以判定。宁可少判也不要误判：把某个真实前端路由误判成资源会导致它 404。
func isAssetLikePath(rel string) bool {
	if rel == "" {
		return false
	}
	base := rel
	if i := strings.LastIndex(rel, "/"); i >= 0 {
		base = rel[i+1:]
	}
	if base == "" || base[0] == '.' {
		return false
	}
	dot := strings.LastIndex(base, ".")
	if dot <= 0 {
		return false
	}
	return assetExts[strings.ToLower(base[dot:])]
}

// geetestOrigins 是极验 v4 需要的所有来源。
//
// 不加白名单会直接把验证组件打死，而报错只是前端一句「极验脚本加载失败」，
// 从现象上完全看不出是 CSP 干的：
//
//	· script-src 少 static.geetest.com   → gt4.js 加载被拦
//	· connect-src 少 api.geetest.com     → 初始化/校验 XHR 被拦
//	· frame-src 缺省回落到 default-src   → 验证弹窗的 iframe 被拦
//	· img-src 少 static.geetest.com      → 拼图题图片出不来
//	· style-src 少 static.geetest.com    → 弹窗样式丢失
//
// 这里不按「验证开关是否开启」动态裁剪：CSP 是响应头，逐请求读配置只会让
// 行为和后台开关产生隐式耦合（开关一开就坏，且极难定位）。固定放行这一个
// 厂商域名，风险面很小 —— 它只是允许加载极验的脚本，并不允许任意脚本执行。
const (
	geetestScriptSrc  = "https://static.geetest.com"
	geetestConnectSrc = "https://api.geetest.com https://gcaptcha4.geetest.com https://static.geetest.com"
)

// setHTMLSecurityHeaders 给所有返回 HTML 的响应统一加安全头。
//
// 抽成函数是因为「前端未内嵌」的占位页也走 HTML，之前它只设了
// Content-Type 和 Cache-Control，漏掉了 CSP / X-Frame-Options / Referrer-Policy。
// 后果是：二进制里没有前端产物时，SPA 路由的安全头静默消失 ——
// 本地开发用占位页构建、或者构建流程漏掉前端产物时，都不会有人注意到。
// 安全头不该因为「这次返回的是哪张 HTML」而不同。
func setHTMLSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// CSP 限制脚本来源为自身，挡住注入的第三方脚本。
	// 唯一的外部例外是极验（人机验证），见 geetestScriptSrc 上面的说明。
	w.Header().Set("Content-Security-Policy",
		"default-src 'self'; "+
			"script-src 'self' 'unsafe-inline' "+geetestScriptSrc+"; "+
			"style-src 'self' 'unsafe-inline' "+geetestScriptSrc+"; "+
			"img-src 'self' data: blob: "+geetestScriptSrc+"; "+
			"font-src 'self' data: "+geetestScriptSrc+"; "+
			"connect-src 'self' "+geetestConnectSrc+"; "+
			"frame-src 'self' "+geetestScriptSrc+"; "+
			"frame-ancestors 'none'; base-uri 'self'")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
}

// writeNoFrontend 在二进制没有内嵌前端时给出可操作的提示。
func (s *Server) writeNoFrontend(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	setHTMLSecurityHeaders(w)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`<!DOCTYPE html><html lang="zh-CN"><head><meta charset="utf-8">
<title>DNSForge</title><style>body{background:#0B1020;color:#E5E7EB;font:15px/1.7 Inter,"PingFang SC",system-ui,sans-serif;
display:grid;place-items:center;min-height:100vh;margin:0}div{max-width:560px;padding:32px;background:#141A2E;
border:1px solid #1E293B;border-radius:16px}code{background:#0B1020;padding:2px 6px;border-radius:6px;color:#A5B4FC}</style>
</head><body><div><h2 style="margin:0 0 8px">前端未内嵌</h2>
<p>apid 正在运行，但当前二进制里没有前端构建产物。</p>
<p>API 可用：<code>/api/v1/healthz</code>、<code>/api/v1/version</code></p>
<p>要带上前端：<code>cd web &amp;&amp; pnpm install &amp;&amp; pnpm build</code>，把 <code>web/dist</code> 内容拷到
<code>server/internal/api/webdist/dist/</code> 后重新编译 apid。</p>
<p style="color:#94A3B8;font-size:13px">DNS 解析（dnsd）与此无关，不受影响。</p></div></body></html>`))
}

// ListenAddrs 返回实际监听的地址（自检用）。
func (s *Server) ListenAddrs() []string {
	out := []string{s.cfg.API.Listen}
	if s.cfg.API.TLSListen != "" {
		out = append(out, s.cfg.API.TLSListen)
	}
	return out
}

// tlsAvailable 判断能否提供 HTTPS 面板。
func (s *Server) tlsAvailable() bool { return s.certs != nil && s.certs.Available() }

// ensureNoConflict 检查监听地址是否与 DNS 端口冲突。
//
// 这是部署时最容易踩的坑：把 api.tls_listen 也配成 :443，
// 结果 dnsd 先占了端口，apid 起不来，日志只显示 bind: address already in use。
func (s *Server) ensureNoConflict() error {
	dnsPorts := map[string]string{
		portOf(s.cfg.DNS.ListenDOH): "dnsd 的 DoH",
		portOf(s.cfg.DNS.ListenDOT): "dnsd 的 DoT",
		portOf(s.cfg.DNS.ListenUDP): "dnsd 的 UDP DNS",
	}
	for _, addr := range s.ListenAddrs() {
		if who, ok := dnsPorts[portOf(addr)]; ok && who != "" {
			return fmt.Errorf("api 监听地址 %s 与 %s 端口冲突，请改用其它端口", addr, who)
		}
	}
	return nil
}

func portOf(addr string) string {
	if addr == "" {
		return ""
	}
	_, p, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}
	return p
}

// unusedTLSImport 保证 crypto/tls 被引用（TLSConfig 来自 certmgr，
// 但显式保留导入以便未来在此直接构造 tls.Config）。
var _ = tls.VersionTLS12
