package dns

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"

	"github.com/50521136/aegis-dns/server/internal/model"
	"github.com/50521136/aegis-dns/server/internal/rules"
	"github.com/50521136/aegis-dns/server/internal/snapshot"
)

// A generation retains hashes and routing metadata only. Rule payloads live
// exclusively in the compiled RuleSets, never in a second decoded snapshot.
type diskUser struct {
	meta   model.UserSnap
	policy string
}
type diskIndex struct {
	users      map[[32]byte]diskUser
	policies   map[string]string
	global     *rules.GlobalLayer
	globalHash [32]byte
}
type prepared struct {
	diskIndex
	compiled map[string]*rules.RuleSet
	reused   map[string]bool
	base     *registrySnapshot
}

func prepareFile(f *os.File, prev *registrySnapshot) (*model.Snapshot, *prepared, error) {
	p := &prepared{diskIndex: diskIndex{users: make(map[[32]byte]diskUser), policies: make(map[string]string)}, compiled: make(map[string]*rules.RuleSet), reused: make(map[string]bool), base: prev}
	var reuse bool
	initHeader := func(s *model.Snapshot) error {
		if s.Schema > model.SnapshotSchema {
			return fmt.Errorf("不支持快照版本 %d", s.Schema)
		}
		raw, err := json.Marshal(s.Global)
		if err != nil {
			return err
		}
		p.globalHash = sha256.Sum256(raw)
		if prev.disk != nil && prev.disk.globalHash == p.globalHash {
			p.global = prev.disk.global
			reuse = s.Version == prev.version+1 && len(s.ChangedUsers) > 0 && reflect.DeepEqual(prev.defaults, s.Defaults) && s.Defaults.FallbackPolicy != model.FallbackBlocklistOnly
		} else {
			p.global = rules.BuildGlobal(&s.Global)
		}
		return nil
	}
	visit := func(s *model.Snapshot, b []byte) error {
		if p.global == nil {
			if err := initHeader(s); err != nil {
				return err
			}
		}
		key := sha256.Sum256(b)
		var entry diskUser
		if reuse {
			entry = prev.disk.users[key]
		}
		u := entry.meta
		if old := prev.LookupClientID(u.ClientID); u.UserID != "" && old != nil && old.UserID == u.UserID {
			p.reused[u.UserID] = true
		} else {
			if len(b) == 0 || b[0] != '{' {
				return errors.New("无效的用户快照")
			}
			if err := snapshot.DecodeUser(b, &u); err != nil {
				return err
			}
			entry.policy = snapshot.UserPolicy(u)
			p.compiled[u.UserID] = compileRules(p.global, &u)
			u.SubAllow = nil
			u.Rules = nil
			if s.Defaults.FallbackPolicy != model.FallbackBlocklistOnly {
				u.SubBlock = nil
			}
			entry.meta = u
			entry.meta.SubBlock = nil
		}
		if _, exists := p.policies[u.UserID]; exists {
			return fmt.Errorf("重复的用户 ID %q", u.UserID)
		}
		p.users[key] = entry
		p.policies[u.UserID] = entry.policy
		s.Users = append(s.Users, u)
		return nil
	}
	s, err := snapshot.Walk(f, visit)
	if errors.Is(err, snapshot.ErrFieldOrder) {
		if _, err = f.Seek(0, io.SeekStart); err != nil {
			return nil, nil, err
		}
		s, err = snapshot.Decode(f, f.Name())
		if err != nil {
			return nil, nil, err
		}
		// Noncanonical ordering: no reuse until a canonical file is loaded.
		s.ChangedUsers = nil
		p = &prepared{diskIndex: diskIndex{policies: make(map[string]string)}, compiled: make(map[string]*rules.RuleSet), base: prev}
		if err = initHeader(s); err != nil {
			return nil, nil, err
		}
		for i := range s.Users {
			u := &s.Users[i]
			if _, exists := p.policies[u.UserID]; exists {
				return nil, nil, errors.New("重复用户")
			}
			p.policies[u.UserID] = snapshot.UserPolicy(*u)
			p.compiled[u.UserID] = compileRules(p.global, u)
		}
	}
	if err != nil {
		return nil, nil, err
	}
	if p.global == nil {
		if err = initHeader(s); err != nil {
			return nil, nil, err
		}
	}
	seen := make(map[string]bool, len(s.Users))
	for _, u := range s.Users {
		if u.UserID == "" {
			return nil, nil, errors.New("快照用户缺少 ID")
		}
		cid := strings.ToLower(u.ClientID)
		if cid != "" && seen[cid] {
			return nil, nil, errors.New("重复接入 ID")
		}
		seen[cid] = true
	}
	return s, p, nil
}
