package snapshot

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/50521136/aegis-dns/server/internal/model"
	"github.com/50521136/aegis-dns/server/internal/store"
)

// Index is immutable after publication. Keep only offsets, hashes and counts,
// never the decoded lists or the previous file descriptor.
type Index struct {
	version      int64
	common       [32]byte
	parts        map[string]part
	Users, Rules int
}
type part struct {
	offset, length int64
	meta, digest   [32]byte
	rules          int
}

var errBadBase = errors.New("previous snapshot changed")

// Publish writes a complete v2 snapshot. ChangedUsers is a hint for one
// generation only. Never copy fragments across a failed publish or restart.
func Publish(ctx context.Context, st *store.Store, path string, version int64, changed []string, prev *Index) (*Index, error) {
	if len(changed) > 0 && prev != nil && prev.version+1 == version {
		if f, err := os.Open(path); err == nil {
			defer f.Close()
			idx, err := publish(ctx, st, path, version, changed, prev, f)
			if !errors.Is(err, errBadBase) {
				return idx, err
			}
		}
	}
	if version > 1 {
		changed = nil
	}
	return publish(ctx, st, path, version, changed, nil, nil)
}

func publish(ctx context.Context, st *store.Store, path string, version int64, changed []string, prev *Index, base *os.File) (*Index, error) {
	pending, err := st.PendingSubscriptionPublishes(ctx)
	if err != nil {
		return nil, fmt.Errorf("读取待发布订阅变更失败: %w", err)
	}
	s, err := metadata(ctx, st, version, changed)
	if err != nil {
		return nil, err
	}
	keys, err := st.SubscriptionKeys(ctx)
	if err != nil {
		return nil, err
	}
	users := s.Users
	s.Users = nil
	next := &Index{version: version, Users: len(users), parts: make(map[string]part, len(users))}
	dirty := make(map[string]bool, len(changed))
	for _, id := range changed {
		dirty[id] = true
	}
	// A quota rollover or changed client ID may affect a tenant outside the
	// caller's list. Include every metadata change in the runtime notification.
	for i := range users {
		u := &users[i]
		data, err := json.Marshal(struct {
			User          *model.UserSnap
			Subscriptions string
		}{u, keys[u.UserID]})
		if err != nil {
			return nil, err
		}
		key := sha256.Sum256(data)
		next.parts[u.UserID] = part{meta: key}
		// Independent SQLite writers can mark an owner pending without bumping sub_revision.
		_, pendingOwner := pending[u.UserID]
		if prev != nil && !dirty[u.UserID] && (pendingOwner || prev.parts[u.UserID].meta != key) {
			dirty[u.UserID] = true
			s.ChangedUsers = append(s.ChangedUsers, u.UserID)
		}
	}
	s.Global.SubBlock, s.Global.SubAllow, err = st.AllGlobalSubEntries(ctx)
	if err != nil {
		return nil, err
	}
	s.GlobalFingerprint = GlobalPolicy(s)
	// Even an older dnsd must rebuild every runtime on a global change.
	common, err := json.Marshal(struct {
		Defaults model.Defaults
		GlobalFP string
	}{s.Defaults, s.GlobalFingerprint})
	if err != nil {
		return nil, err
	}
	next.common = sha256.Sum256(common)
	if prev != nil && prev.common != next.common {
		s.ChangedUsers = nil
	}
	header, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	// Keep version first for ReadVersion. Refuse layout drift instead of
	// emitting an incomplete file if the model ever moves the users field.
	const tail = `"users":null}`
	if !bytes.HasSuffix(header, []byte(tail)) {
		return nil, fmt.Errorf("unexpected snapshot schema")
	}
	header = append(header[:len(header)-len(tail)], "\"users\":[\n"...)
	err = atomicWrite(path, func(dst io.Writer) error {
		w := bufio.NewWriterSize(dst, 64<<10)
		buf := make([]byte, 64<<10)
		if _, err := w.Write(header); err != nil {
			return err
		}
		offset := int64(len(header))
		for i, u := range users {
			if err := ctx.Err(); err != nil {
				return err
			}
			if i != 0 {
				if _, err := w.WriteString(",\n"); err != nil {
					return err
				}
				offset += 2
			}
			p := next.parts[u.UserID]
			p.offset = offset
			if prev != nil && !dirty[u.UserID] {
				old := prev.parts[u.UserID]
				h := sha256.New()
				n, err := io.CopyBuffer(io.MultiWriter(w, h), io.NewSectionReader(base, old.offset, old.length), buf)
				if err != nil {
					return err
				}
				if n != old.length || !bytes.Equal(h.Sum(nil), old.digest[:]) {
					return errBadBase
				}
				p.length = n
				p.digest = old.digest
				p.rules = old.rules
			} else {
				u.SubBlock, u.SubAllow, err = st.SubEntriesByUser(ctx, u.UserID)
				if err != nil {
					return err
				}
				u.Fingerprint = userFingerprint(nil, u)
				data, err := json.Marshal(u)
				if err != nil {
					return err
				}
				if _, err = w.Write(data); err != nil {
					return err
				}
				p.length = int64(len(data))
				p.digest = sha256.Sum256(data)
				p.rules = len(u.Rules) + len(u.SubAllow) + len(u.SubBlock)
			}
			next.parts[u.UserID] = p
			offset += p.length
			next.Rules += p.rules
		}
		if _, err := w.WriteString("]}\n"); err != nil {
			return err
		}
		if err := w.Flush(); err != nil {
			return err
		}
		return ctx.Err()
	})
	if err != nil {
		return nil, err
	}
	if err := st.AcknowledgeSubscriptionPublishes(ctx, pending); err != nil {
		return nil, fmt.Errorf("确认订阅快照已持久化失败: %w", err)
	}
	return next, nil
}
