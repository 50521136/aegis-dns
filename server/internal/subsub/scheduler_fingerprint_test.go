package subsub

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/50521136/aegis-dns/server/internal/model"
	"github.com/50521136/aegis-dns/server/internal/store"
)

func newFingerprintSub(t testing.TB, st *store.Store, url string) *model.Subscription {
	t.Helper()
	u, err := st.CreateUser(t.Context(), "refresh", "refresh@test.local", "x", model.RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	sub := &model.Subscription{UserID: u.ID, Name: "mixed", URL: url, ListType: model.ListBlock, Format: "auto", Enabled: true}
	if err := st.CreateSub(t.Context(), sub); err != nil {
		t.Fatal(err)
	}
	return sub
}

func subRevision(t *testing.T, st *store.Store, sub *model.Subscription) string {
	t.Helper()
	rev, err := st.GetMeta(t.Context(), "sub_revision:"+sub.UserID)
	if err != nil {
		t.Fatal(err)
	}
	return rev
}

// HTTP 200 的响应头、注释、顺序、重复条目和忽略的改写都变了，实际拦放集合不变。
func TestRefresh200SameEffectiveMixedEntries(t *testing.T) {
	ctx := t.Context()
	const modified = "Wed, 15 Nov 2023 12:00:00 GMT"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.Header().Set("ETag", `"v2"`)
			w.Header().Set("Last-Modified", modified)
			fmt.Fprint(w, "! new\n@@||ok.example^\nother.example\n||OK.example^\n||ads.example^\nads.example\n192.0.2.1 ignore.example\n")
			return
		}
		w.Header().Set("ETag", `"v1"`)
		fmt.Fprint(w, "ads.example\nother.example\n@@||ok.example^\n")
	}))
	defer srv.Close()
	st := newSubTestStore(t)
	sub := newFingerprintSub(t, st, srv.URL)
	m, calls := newRecordingManager(t, st)
	first, err := m.Refresh(ctx, sub)
	if err != nil || first.NotModified || first.LastCount != 3 || len(calls()) != 1 {
		t.Fatalf("首次刷新失败: %+v, err=%v, calls=%v", first, err, calls())
	}
	rev := subRevision(t, st, sub)
	if rev == "" {
		t.Fatal("首次入库未更新版本")
	}
	if err := st.UpdateSubStatus(ctx, sub.ID, `"v1"`, "", "error: timeout", 1, 3, 2); err != nil {
		t.Fatal(err)
	}
	sub, err = st.GetSubByID(ctx, sub.ID)
	if err != nil {
		t.Fatal(err)
	}
	res, err := m.Refresh(ctx, sub)
	if err != nil {
		t.Fatal(err)
	}
	if got := subRevision(t, st, sub); !res.NotModified || len(calls()) != 1 || got != rev {
		t.Errorf("有效条目未变却重建了快照: result=%+v, calls=%v, revision=%s -> %s", res, calls(), rev, got)
	}
	got, err := st.GetSubByID(ctx, sub.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastETag != `"v2"` || got.LastModified != modified || got.LastFetched <= 1 || got.LastFetched != res.FetchedAt ||
		got.LastStatus != "ok: 忽略 1 条指向固定 IP 的改写" || got.LastStatus != res.LastStatus || got.FailCount != 0 || got.LastCount != 3 || res.LastCount != 3 {
		t.Fatalf("HTTP 200 必须更新抓取信息: %+v, result=%+v", got, res)
	}
}

func TestRefresh200KindChangeRollsBackAndRetries(t *testing.T) {
	ctx := t.Context()
	st := newSubTestStore(t)
	srv := newStaticListServer(t, "flip.example\n")
	sub := newFingerprintSub(t, st, srv.URL)
	m, calls := newRecordingManager(t, st)
	if _, err := m.Refresh(ctx, sub); err != nil {
		t.Fatal(err)
	}
	sub, err := st.GetSubByID(ctx, sub.ID)
	if err != nil {
		t.Fatal(err)
	}
	sub.ListType = model.ListAllow
	if err := st.UpdateSub(ctx, sub); err != nil {
		t.Fatal(err)
	}
	// 在写完条目和指纹之后让版本更新失败，确认整个事务回滚。
	db, err := sql.Open("sqlite", st.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `CREATE TRIGGER fail_version BEFORE UPDATE ON meta
		WHEN NEW.k GLOB 'sub_revision:*' BEGIN SELECT RAISE(ABORT, 'reject version'); END;`); err != nil {
		t.Fatal(err)
	}
	res, err := m.RefreshForce(ctx, sub)
	if err == nil || !strings.Contains(err.Error(), "reject version") || res.NotModified || len(calls()) != 1 || subRevision(t, st, sub) != "1" {
		t.Fatalf("写入失败不应通知或更新版本: %+v, err=%v, calls=%v", res, err, calls())
	}
	block, allow, err := st.SubEntriesByUser(ctx, sub.UserID)
	if err != nil || !slices.Equal(block, []string{"flip.example"}) || len(allow) != 0 {
		t.Fatalf("写入失败应保留原规则: %v %v, err=%v", block, allow, err)
	}
	failed, err := st.GetSubByID(ctx, sub.ID)
	if err != nil || failed.FailCount != 1 || failed.LastCount != 1 || res.LastCount != 1 || !strings.HasPrefix(failed.LastStatus, "error") {
		t.Errorf("写入失败应保留条数并记录失败: %+v, result=%+v, err=%v", failed, res, err)
	}
	if _, err := db.ExecContext(ctx, `DROP TRIGGER fail_version`); err != nil {
		t.Fatal(err)
	}
	res, err = m.RefreshForce(ctx, sub)
	if err != nil || res.NotModified || len(calls()) != 2 || subRevision(t, st, sub) != "2" {
		t.Fatalf("同一域名切换为放行必须生效: %+v, err=%v, calls=%v", res, err, calls())
	}
	block, allow, err = st.SubEntriesByUser(ctx, sub.UserID)
	if err != nil || len(block) != 0 || !slices.Equal(allow, []string{"flip.example"}) {
		t.Fatalf("重试未写入新规则: %v %v, err=%v", block, allow, err)
	}
	res, err = m.RefreshForce(ctx, sub)
	if err != nil || !res.NotModified || len(calls()) != 2 || subRevision(t, st, sub) != "2" {
		t.Fatalf("强制重拉后规则不变应跳过: %+v, err=%v, calls=%v", res, err, calls())
	}
}

func TestRefresh200ParseFailureKeepsLastSuccess(t *testing.T) {
	ctx := t.Context()
	st := newSubTestStore(t)
	var invalid atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if invalid.Load() {
			w.Header().Set("ETag", `"invalid"`)
			fmt.Fprint(w, "! no rules\n")
			return
		}
		w.Header().Set("ETag", `"valid"`)
		fmt.Fprint(w, "kept.test\n")
	}))
	defer srv.Close()
	sub := newFingerprintSub(t, st, srv.URL)
	m, calls := newRecordingManager(t, st)
	if _, err := m.Refresh(ctx, sub); err != nil {
		t.Fatal(err)
	}
	// 同一订阅排队的请求可能带着上一次写入之前的对象。
	invalid.Store(true)
	res, err := m.Refresh(ctx, sub)
	if err == nil || res.NotModified || len(calls()) != 1 || subRevision(t, st, sub) != "1" {
		t.Fatalf("解析失败不应通知或更新版本: %+v, err=%v", res, err)
	}
	got, err := st.GetSubByID(ctx, sub.ID)
	if err != nil || got.LastCount != 1 || res.LastCount != 1 || got.FailCount != 1 || got.LastETag != `"valid"` {
		t.Errorf("解析失败覆盖上次成功元数据: %+v, result=%+v, err=%v", got, res, err)
	}
	invalid.Store(false)
	res, err = m.Refresh(ctx, sub)
	if err != nil || !res.NotModified || len(calls()) != 1 || subRevision(t, st, sub) != "1" {
		t.Fatalf("恢复后有效内容未变: %+v, err=%v", res, err)
	}
}

func TestRefreshAllLoadsEachSubscriptionWhenDue(t *testing.T) {
	ctx := t.Context()
	st := newSubTestStore(t)
	var downloads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downloads.Add(1)
		fmt.Fprint(w, "rules.example\n")
	}))
	defer srv.Close()
	first := newFingerprintSub(t, st, srv.URL+"/a")
	second := *first
	second.URL = srv.URL + "/a#same-source"
	second.ListType = model.ListAllow
	if err := st.CreateSub(ctx, &second); err != nil {
		t.Fatal(err)
	}
	last := *first
	last.URL = srv.URL + "/z"
	if err := st.CreateSub(ctx, &last); err != nil {
		t.Fatal(err)
	}
	// 刷新前一组时停用后一组，后续任务不能再拿整轮开始时的旧对象拉取。
	m, _ := newRecordingManager(t, st)
	var notified int
	m.onChanged = func(_ context.Context, uid string, global bool) {
		notified++
		pending, err := st.PendingSubscriptionPublishes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.AcknowledgeSubscriptionPublishes(ctx, pending); err != nil {
			t.Fatal(err)
		}
		if notified == 1 {
			last.Enabled = false
			if err := st.UpdateSub(ctx, &last); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i := 1; i <= 2; i++ {
		n, failed := m.RefreshAll(ctx)
		if n != 2 || failed != 0 || downloads.Load() != int32(i) || notified != 2 {
			t.Fatalf("第 %d 轮: 刷新 %d，失败 %d，下载 %d，通知 %d", i, n, failed, downloads.Load(), notified)
		}
	}
	block, allow, err := st.SubEntriesByUser(ctx, first.UserID)
	if err != nil || !slices.Equal(block, []string{"rules.example"}) || !slices.Equal(allow, []string{"rules.example"}) {
		t.Fatalf("同源不同类型不能串规则: %v %v, err=%v", block, allow, err)
	}
	// 定时任务同样只拉取一次，两个订阅仍各自核对指纹。
	scheduled, calls := newRecordingManager(t, st)
	s := NewScheduler(scheduled, 24, scheduled.log)
	s.jitter = time.Second
	s.runSpread(ctx)
	if downloads.Load() != 3 || len(calls()) != 0 || subRevision(t, st, first) != "2" {
		t.Fatalf("定时刷新重复拉取或重建: downloads=%d, calls=%v", downloads.Load(), calls())
	}
}

func TestRefresh200FingerprintAfterLimit(t *testing.T) {
	ctx := t.Context()
	st := newSubTestStore(t)
	var body atomic.Value
	body.Store("one.test\ntwo.test\n@@||keep.test^\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, body.Load())
	}))
	defer srv.Close()
	sub := newFingerprintSub(t, st, srv.URL)
	m, calls := newRecordingManager(t, st)
	set, err := st.GetSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	set.MaxSubEntries = 1
	if err := st.SaveSettingsAndInvalidate(ctx, set); err != nil {
		t.Fatal(err)
	}
	check := func(s *refreshSession, unchanged bool, n, wantCalls int) {
		t.Helper()
		res, err := m.refresh(ctx, sub, false, s)
		if err != nil || res.NotModified != unchanged || res.LastCount != n || len(calls()) != wantCalls {
			t.Fatalf("截断后结果异常: %+v, err=%v, calls=%v", res, err, calls())
		}
	}
	check(nil, false, 2, 1)
	body.Store("one.test\nthree.test\n@@||keep.test^\n")
	check(nil, true, 2, 1)
	body.Store("one.test\nthree.test\n@@||other.test^\n")
	sess := newRefreshSession()
	check(sess, false, 2, 2)
	set.MaxSubEntries = 2
	if err := st.SaveSettingsAndInvalidate(ctx, set); err != nil {
		t.Fatal(err)
	}
	// 再用同一份共享解析结果，应能恢复之前被截断的主类规则。
	check(sess, false, 3, 3)
	block, allow, err := st.SubEntriesByUser(ctx, sub.UserID)
	slices.Sort(block)
	if err != nil || !slices.Equal(block, []string{"one.test", "three.test"}) || !slices.Equal(allow, []string{"other.test"}) {
		t.Fatalf("主类或例外规则丢失: %v %v, err=%v", block, allow, err)
	}
}

func TestShared304RequiresMatchingValidatorsAndPriorContent(t *testing.T) {
	ctx := t.Context()
	st := newSubTestStore(t)
	first := newFingerprintSub(t, st, "http://content.example.test/list")
	secondUser, err := st.CreateUser(ctx, "new-refresh", "new-refresh@test.local", "x", model.RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	second := &model.Subscription{UserID: secondUser.ID, Name: "new", URL: first.URL, ListType: model.ListBlock, Format: "auto", Enabled: true}
	if err := st.CreateSub(ctx, second); err != nil {
		t.Fatal(err)
	}
	if err := st.ReplaceSubEntriesMixed(ctx, first.ID, []store.SubEntry{{Domain: "old.test", Kind: "block"}}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateSubStatus(ctx, first.ID, `"v1"`, "", "ok", time.Now().Unix(), 1, 0); err != nil {
		t.Fatal(err)
	}
	var gotFirst, gotSecond atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == `"v1"` {
			gotFirst.Store(true)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		gotSecond.Store(true)
		w.Header().Set("ETag", `"v2"`)
		fmt.Fprintln(w, "fresh.test")
	}))
	defer srv.Close()
	first.URL, second.URL = srv.URL, srv.URL
	if err := st.UpdateSub(ctx, first); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateSub(ctx, second); err != nil {
		t.Fatal(err)
	}
	first, err = st.GetSubByID(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	second, err = st.GetSubByID(ctx, second.ID)
	if err != nil {
		t.Fatal(err)
	}
	m, _ := newRecordingManager(t, st)
	sess := newRefreshSession()
	if res, err := m.refresh(ctx, first, false, sess); err != nil || !res.NotModified {
		t.Fatalf("first refresh=%+v err=%v", res, err)
	}
	if res, err := m.refresh(ctx, second, false, sess); err != nil || res.NotModified {
		t.Fatalf("new follower must fetch a body: result=%+v err=%v", res, err)
	}
	block, _, err := st.SubEntriesByUser(ctx, second.UserID)
	if err != nil || !slices.Equal(block, []string{"fresh.test"}) || !gotFirst.Load() || !gotSecond.Load() {
		t.Fatalf("new follower rules=%v first=%v second=%v err=%v", block, gotFirst.Load(), gotSecond.Load(), err)
	}
}

// 复用已下载和解析的同源结果，单独测量命中指纹时的分配和入库开销。
func BenchmarkRefresh200Unchanged(b *testing.B) {
	ctx := b.Context()
	st, err := store.Open(filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer st.Close()
	sub := newFingerprintSub(b, st, "https://example.invalid/list")
	m := NewManager(st, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	sess := newRefreshSession()
	key := CanonicalURL(sub.URL) + "\x00" + sub.LastETag + "\x00" + sub.LastModified
	fr, _ := sess.fetch.do(key, func() (*FetchResult, error) { return &FetchResult{StatusCode: http.StatusOK}, nil })
	parsed := &ParseResult{Entries: make([]Entry, 10000)}
	for i := range parsed.Entries {
		parsed.Entries[i] = Entry{Domain: fmt.Sprintf("d%05d.example", i), Kind: "block"}
	}
	sess.parse.put(parseKey{fr, sub.Format, sub.ListType}, parsed)
	if _, err := m.refresh(ctx, sub, false, sess); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		res, err := m.refresh(ctx, sub, false, sess)
		if err != nil || !res.NotModified {
			b.Fatalf("未命中: %+v, err=%v", res, err)
		}
	}
}
