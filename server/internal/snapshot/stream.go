package snapshot

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"

	"github.com/50521136/aegis-dns/server/internal/model"
)

// borrowedJSON visits one validated value while the decoder owns the bytes.
// The callback must not retain b. This avoids copying multi-MB RawMessages.
type borrowedJSON func([]byte) error

func (visit borrowedJSON) UnmarshalJSON(b []byte) error { return visit(b) }

// Walk decodes the header and visits one tenant at a time. The visitor owns
// the decision about what to retain in s.Users. Never publish before Walk
// returns: invalid trailing bytes must discard the entire candidate.
func Walk(f *os.File, visit func(s *model.Snapshot, raw []byte) error) (*model.Snapshot, error) {
	dec := json.NewDecoder(f)
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if tok != json.Delim('{') {
		return nil, errors.New("快照必须是 JSON 对象")
	}
	s := new(model.Snapshot)
	fields := map[string]any{}
	v := reflect.ValueOf(s).Elem()
	for i := 0; i < v.NumField(); i++ {
		key, _, _ := strings.Cut(v.Type().Field(i).Tag.Get("json"), ",")
		fields[key] = v.Field(i).Addr().Interface()
	}
	seen := map[string]bool{}
	for dec.More() {
		name, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key := strings.ToLower(name.(string))
		if seen[key] {
			return nil, fmt.Errorf("重复的快照字段 %q", key)
		}
		seen[key] = true
		if key != "users" {
			dst, ok := fields[key]
			if !ok {
				skip := borrowedJSON(func([]byte) error { return nil })
				dst = &skip
			}
			if err := dec.Decode(dst); err != nil {
				return nil, err
			}
			continue
		}
		token, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if token != nil {
			if token != json.Delim('[') {
				return nil, errors.New("users 必须是数组")
			}
			// Publish puts one complete user object on each line. Avoid the
			// extra scanner pass through every domain on this layout. Check
			// the exact marker on the same open file without moving its cursor.
			const marker = "\"users\":[\n"
			var tag [len(marker)]byte
			if _, err := f.ReadAt(tag[:], dec.InputOffset()-int64(len(marker))+1); err == nil && string(tag[:]) == marker {
				return walkLines(io.MultiReader(dec.Buffered(), f), s, visit)
			}
			user := borrowedJSON(func(b []byte) error { return visit(s, b) })
			for dec.More() {
				if err := dec.Decode(&user); err != nil {
					return nil, err
				}
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
		}
		// Older third-party writers may use a different field order. Restart
		// from the same inode so an atomic replacement cannot mix generations.
		if dec.More() {
			return nil, ErrFieldOrder
		}
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		if err == nil {
			err = errors.New("包含多个 JSON 值")
		}
		return nil, err
	}
	return s, nil
}

var ErrFieldOrder = errors.New("快照布局需要完整解码")

// Policy fingerprints are computed independently of any fp supplied on disk.
func UserPolicy(u model.UserSnap) string { return userFingerprint(nil, u) }
func GlobalPolicy(s *model.Snapshot) string {
	return globalFingerprint(&model.GlobalSettings{AllowRootDomain: s.Defaults.AllowRootDomain}, s)
}

// Each record is checked by the visitor (decode or match a digest of an
// already decoded record). Delimiters and EOF are verified here. Reuse
// storage across large records without setting a scanner token limit.
func walkLines(src io.Reader, s *model.Snapshot, visit func(*model.Snapshot, []byte) error) (*model.Snapshot, error) {
	r := bufio.NewReaderSize(src, 64<<10)
	if c, err := r.ReadByte(); err != nil || c != '\n' {
		return nil, errors.New("无效的快照分隔符")
	}
	var buf []byte
	for i := 0; ; i++ {
		buf = buf[:0]
		for {
			part, err := r.ReadSlice('\n')
			if len(buf)+len(part) > cap(buf) {
				grown := make([]byte, len(buf), max(2*cap(buf), len(buf)+len(part)))
				copy(grown, buf)
				buf = grown
			}
			buf = append(buf, part...)
			if err == bufio.ErrBufferFull {
				continue
			}
			if err != nil && err != io.EOF {
				return nil, err
			}
			break
		}
		line := bytes.Trim(buf, " \t\r\n")
		final := bytes.HasSuffix(line, []byte("]}"))
		if final {
			line = bytes.Trim(line[:len(line)-2], " \t\r\n")
		} else if bytes.HasSuffix(line, []byte(",")) {
			line = bytes.Trim(line[:len(line)-1], " \t\r\n")
		} else {
			return nil, ErrFieldOrder
		}
		if !(final && i == 0 && len(line) == 0) {
			if len(line) == 0 || line[0] != '{' || line[len(line)-1] != '}' {
				return nil, ErrFieldOrder
			}
			if err := visit(s, line); err != nil {
				// A newline after [ does not guarantee one user per line.
				// Multiple objects or a split object can be valid in context.
				// Callers discard provisional results and decode the same file.
				var syntax *json.SyntaxError
				if errors.As(err, &syntax) {
					return nil, ErrFieldOrder
				}
				return nil, err
			}
		}
		if final {
			for {
				part, err := r.ReadSlice('\n')
				if len(bytes.Trim(part, " \t\r\n")) != 0 {
					return nil, errors.New("快照尾部包含额外数据")
				}
				if err == io.EOF {
					return s, nil
				}
				if err != nil && err != bufio.ErrBufferFull {
					return nil, err
				}
			}
		}
	}
}

// DecodeUser sizes the large literal arrays in advance. Counts are hints
// only; the JSON decoder still validates the complete object and lengths.
func DecodeUser(b []byte, u *model.UserSnap) error {
	if len(b) > 32<<10 {
		reserve := func(key string) []string {
			_, tail, found := bytes.Cut(b, []byte(key))
			if !found {
				return nil
			}
			list, _, ok := bytes.Cut(tail, []byte("]"))
			if !ok {
				return nil
			}
			return make([]string, 0, bytes.Count(list, []byte(`","`))+1)
		}
		u.SubBlock = reserve(`"sub_block":[`)
		u.SubAllow = reserve(`"sub_allow":[`)
	}
	return json.Unmarshal(b, u)
}
