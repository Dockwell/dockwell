// SPDX-License-Identifier: AGPL-3.0-only

package drain

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/url"
	"sort"
	"strings"
	"unicode/utf8"
)

// Masker belongs to one source and its producing revision only.
type Masker struct{ forms []string }

// NewMasker builds all representations or refuses the entire source.
func NewMasker(values []string) (*Masker, error) {
	m := &Masker{}
	left := 512 << 10
	seen := map[string]bool{}
	// Docker splits PEMs and other multiline values at the newline.
	// Keep the original as well for escaped or URL-encoded forms.
	for _, v := range values {
		if strings.Contains(v, "\n") {
			for line := range strings.SplitSeq(v, "\n") {
				if line = strings.TrimSuffix(line, "\r"); len(line) >= 8 {
					values = append(values, line)
				}
			}
		}
	}
	for _, v := range values {
		if len(v) < 8 {
			continue
		}
		if len(v) > left {
			return nil, errors.New("the service has too many secrets to mask")
		}
		j, _ := json.Marshal(v)
		var raw bytes.Buffer
		enc := json.NewEncoder(&raw)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(v)
		q := url.QueryEscape(v)
		for _, f := range []string{v, string(j[1 : len(j)-1]), raw.String()[1 : raw.Len()-2], q, strings.ReplaceAll(q, "+", "%20"), url.PathEscape(v)} {
			if seen[f] {
				continue
			}
			left -= len(f) + 32
			if left < 0 {
				return nil, errors.New("the service has too many secrets to mask")
			}
			seen[f] = true
			m.forms = append(m.forms, f)
		}
	}
	sort.Slice(m.forms, func(i, j int) bool { return len(m.forms[i]) > len(m.forms[j]) })
	return m, nil
}

// Line masks before cutting, taking the union of overlapping matches. A
// reader that lost any bytes before this point cannot export the record.
func (m *Masker) Line(raw []byte, cut bool) (string, bool) {
	if cut || len(raw) > 64<<10 {
		return "", true
	}
	if len(m.forms) == 0 && utf8.Valid(raw) {
		length := min(len(raw), 16<<10)
		for length > 0 && length < len(raw) && !utf8.RuneStart(raw[length]) {
			length--
		}
		return string(raw[:length]), length < len(raw)
	}
	var covered [1 << 10]uint64
	for _, form := range m.forms {
		last := 0
		for start := 0; start < len(raw); {
			i := bytes.Index(raw[start:], []byte(form))
			if i < 0 {
				break
			}
			i += start
			for j := max(i, last); j < i+len(form); j++ {
				covered[j/64] |= 1 << uint(j%64)
			}
			last = i + len(form)
			start = i + 1
		}
	}
	var dst strings.Builder
	masked := false
	for i, b := range raw {
		if covered[i/64]&(1<<uint(i%64)) != 0 {
			if !masked {
				dst.WriteString("[masked]")
			}
			masked = true
		} else {
			masked = false
			dst.WriteByte(b)
		}
		if dst.Len() > 16<<10 {
			break
		}
	}
	s := strings.ToValidUTF8(dst.String(), "�")
	truncated := len(s) > 16<<10
	if truncated {
		s = s[:16<<10]
		for s != "" && !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
	}
	return s, truncated
}
