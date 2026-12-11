package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"strconv"
	"strings"
)

const maxNumericTokenBytes = 64

// emberInteger computes the exact mathematical integer represented by a JSON
// number without floating-point conversion or unbounded exponent expansion.
func emberInteger(token string) (string, bool) {
	if len(token) > maxNumericTokenBytes || !json.Valid([]byte(token)) {
		return token, false
	}
	if token == "" || (token[0] != '-' && (token[0] < '0' || token[0] > '9')) {
		return token, false
	}
	s := token
	negative := strings.HasPrefix(s, "-")
	if negative {
		s = s[1:]
	}
	exponent := 0
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		v, err := strconv.Atoi(s[i+1:])
		if err != nil || v > 1000 || v < -1000 {
			if strings.Trim(strings.ReplaceAll(s[:i], ".", ""), "0") == "" {
				return "0", true
			}
			return token, false
		}
		exponent = v
		s = s[:i]
	}
	if i := strings.IndexByte(s, '.'); i >= 0 {
		exponent -= len(s) - i - 1
		s = s[:i] + s[i+1:]
	}
	s = strings.TrimLeft(s, "0")
	if s == "" {
		return "0", true
	}
	if exponent < 0 {
		if -exponent > len(s) {
			return token, false
		}
		for _, c := range s[len(s)+exponent:] {
			if c != '0' {
				return token, false
			}
		}
		s = strings.TrimLeft(s[:len(s)+exponent], "0")
		if s == "" {
			return "0", true
		}
	} else if len(s)+exponent > 19 {
		return token, false
	} else {
		s += strings.Repeat("0", exponent)
	}
	if negative {
		s = "-" + s
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return token, false
	}
	return strconv.FormatInt(v, 10), true
}

func museEmberResponseScope(policy codexHTTPPolicy, account *Account, original, mapped string) bool {
	return !policy.usesFixedExecContract() && account != nil && account.IsOpenAIApiKey() && isOpenAIMuseEmberModel(original, mapped)
}

func emberArguments(raw string, params []string) string {
	if len(params) == 0 || !json.Valid([]byte(raw)) {
		return raw
	}
	s := emberArgScanner{params: params, continueAfterOverflow: true}
	return s.feed(raw)
}

// emberField finds an object field's raw value without re-encoding neighbors.
// The caller supplies validated JSON and an object span.
func emberField(b []byte, start, end int, field string) (int, int, bool) {
	i := skipOpenAIWSJSONSpace(b, start)
	if i >= end || b[i] != '{' {
		return 0, 0, false
	}
	i++
	for i < end {
		i = skipOpenAIWSJSONSpace(b, i)
		if i >= end || b[i] != '"' {
			break
		}
		j := scanOpenAIWSJSONString(b, i)
		if j > end {
			break
		}
		var key string
		if json.Unmarshal(b[i:j], &key) != nil {
			return 0, 0, false
		}
		i = skipOpenAIWSJSONSpace(b, j)
		if i >= end || b[i] != ':' {
			break
		}
		i = skipOpenAIWSJSONSpace(b, i+1)
		if i >= end {
			break
		}
		j = skipOpenAIWSJSONValue(b, i)
		if j > end {
			break
		}
		if key == field {
			return i, j, true
		}
		i = skipOpenAIWSJSONSpace(b, j)
		if i >= end || b[i] != ',' {
			break
		}
		i++
	}
	return 0, 0, false
}

type emberItem struct {
	Type      string `json:"type"`
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	ID        string `json:"id"`
	Arguments string `json:"arguments"`
}

func emberItemEdit(b []byte, a, z int, skip func(string) bool) (int, int, []byte, bool) {
	var item emberItem
	if json.Unmarshal(b[a:z], &item) != nil || item.Type != "function_call" || (skip != nil && skip(item.ID)) {
		return 0, 0, nil, false
	}
	params := openAIMuseEmberToolIntegerParams(item.Namespace, item.Name)
	if len(params) == 0 {
		return 0, 0, nil, false
	}
	value := emberArguments(item.Arguments, params)
	if value == item.Arguments {
		return 0, 0, nil, false
	}
	x, y, ok := emberField(b, a, z, "arguments")
	if !ok || b[x] != '"' {
		return 0, 0, nil, false
	}
	var replacement bytes.Buffer
	enc := json.NewEncoder(&replacement)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(value)
	return x, y, bytes.TrimSuffix(replacement.Bytes(), []byte("\n")), true
}

// emberResponse normalizes all output items in one pass, preserving every
// byte outside each changed arguments JSON string.
func emberResponse(b []byte, wrapped bool, skip func(string) bool) []byte {
	if !json.Valid(b) {
		return b
	}
	a, z := 0, len(b)
	if wrapped {
		var ok bool
		a, z, ok = emberField(b, a, z, "response")
		if !ok {
			return b
		}
	}
	a, z, ok := emberField(b, a, z, "output")
	if !ok || b[a] != '[' {
		return b
	}
	i := a + 1
	last := 0
	var out []byte
	for i < z {
		i = skipOpenAIWSJSONSpace(b, i)
		if i >= z || b[i] == ']' {
			break
		}
		j := skipOpenAIWSJSONValue(b, i)
		if j > z || j <= i {
			return b
		}
		if x, y, repl, changed := emberItemEdit(b, i, j, skip); changed {
			out = append(out, b[last:x]...)
			out = append(out, repl...)
			last = y
		}
		i = skipOpenAIWSJSONSpace(b, j)
		if i < z && b[i] == ',' {
			i++
		} else {
			break
		}
	}
	if last == 0 {
		return b
	}
	return append(out, b[last:]...)
}

type emberStreamEvent struct {
	Type        string    `json:"type"`
	ItemID      string    `json:"item_id"`
	OutputIndex *int      `json:"output_index"`
	Delta       string    `json:"delta"`
	Arguments   string    `json:"arguments"`
	Item        emberItem `json:"item"`
}

type emberStream struct {
	active               map[string]*emberArgScanner
	indices              map[int]string
	failOpenIDs          map[string]bool
	ignored              map[[32]byte]*int
	failOpenAllCompleted bool
}

func newEmberStream() *emberStream {
	return &emberStream{active: make(map[string]*emberArgScanner), indices: make(map[int]string), failOpenIDs: make(map[string]bool), ignored: make(map[[32]byte]*int)}
}

// ignoredCall hashes IDs to bound retained memory even for oversized IDs.
func (s *emberStream) ignoredCall(id string, index *int, release bool) bool {
	key := sha256.Sum256([]byte(id))
	for k, i := range s.ignored {
		if (id != "" && k == key) || (index != nil && i != nil && *i == *index) {
			if release {
				delete(s.ignored, k)
			}
			return true
		}
	}
	return false
}

func (s *emberStream) rememberFail(key string) {
	if s.failOpenAllCompleted || key == "" || len(key) > 128 || len(s.failOpenIDs) >= 256 {
		s.failOpenAllCompleted = true
		return
	}
	s.failOpenIDs[key] = true
}

func (s *emberStream) key(id string, index *int) string {
	if id != "" {
		if _, ok := s.active[id]; !ok && index != nil && strings.HasPrefix(s.indices[*index], "index:") {
			return s.indices[*index]
		}
		return id
	}
	if index != nil {
		return s.indices[*index]
	}
	return ""
}

func (s *emberStream) release(key string, index *int) {
	delete(s.active, key)
	for i, k := range s.indices {
		if k == key {
			delete(s.indices, i)
		}
	}
}

func (s *emberStream) event(b []byte) []byte {
	var e emberStreamEvent
	if json.Unmarshal(b, &e) != nil {
		return b
	}
	if (e.Type == "response.function_call_arguments.delta" || e.Type == "response.function_call_arguments.done") && s.ignoredCall(e.ItemID, e.OutputIndex, e.Type != "response.function_call_arguments.delta") {
		return b
	}
	switch e.Type {
	case "response.output_item.added":
		params := openAIMuseEmberToolIntegerParams(e.Item.Namespace, e.Item.Name)
		if e.Item.Type != "function_call" {
			return b
		}
		if len(params) == 0 {
			if len(s.ignored) >= 256 {
				s.failOpenAllCompleted = true
				return b
			}
			id := e.Item.ID
			if id == "" && e.OutputIndex != nil {
				id = "index:" + strconv.Itoa(*e.OutputIndex)
			}
			if id == "" {
				s.failOpenAllCompleted = true
				return b
			}
			key := sha256.Sum256([]byte(id))
			if _, exists := s.active[id]; exists || s.ignoredCall(id, e.OutputIndex, false) || (e.OutputIndex != nil && s.indices[*e.OutputIndex] != "") {
				s.failOpenAllCompleted = true
				return b
			}
			s.ignored[key] = e.OutputIndex
			return b
		}
		if s.failOpenAllCompleted {
			return b
		}
		if s.ignoredCall(e.Item.ID, e.OutputIndex, false) {
			s.failOpenAllCompleted = true
			return b
		}
		key := e.Item.ID
		if strings.HasPrefix(key, "index:") {
			s.failOpenAllCompleted = true
			s.rememberFail(key)
			return b
		}
		if key == "" && e.OutputIndex != nil {
			key = "index:" + strconv.Itoa(*e.OutputIndex)
		}
		if key == "" || len(key) > 128 || len(s.active) >= 256 {
			s.failOpenAllCompleted = true
			s.rememberFail(key)
			return b
		}
		if s.failOpenIDs[key] {
			return b
		}
		if _, exists := s.active[key]; exists {
			s.failOpenAllCompleted = true
			s.rememberFail(key)
			s.release(key, nil)
			return b
		}
		if e.OutputIndex != nil {
			if previous := s.indices[*e.OutputIndex]; previous != "" {
				s.failOpenAllCompleted = true
				s.rememberFail(previous)
				s.rememberFail(key)
				s.release(previous, nil)
				return b
			}
		}
		s.active[key] = &emberArgScanner{params: params}
		if e.OutputIndex != nil {
			s.indices[*e.OutputIndex] = key
		}
	case "response.function_call_arguments.delta":
		key := s.key(e.ItemID, e.OutputIndex)
		call := s.active[key]
		if call == nil {
			s.rememberFail(key)
			return b
		}
		out := call.feed(e.Delta)
		if call.aborted {
			s.rememberFail(key)
			if strings.HasPrefix(key, "index:") {
				s.failOpenAllCompleted = true
			}
		}
		if out != e.Delta {
			b, _ = setJSONValueBytes(b, "delta", out)
		}
	case "response.function_call_arguments.done":
		key := s.key(e.ItemID, e.OutputIndex)
		call := s.active[key]
		if call == nil {
			s.rememberFail(key)
			return b
		}
		if !call.aborted && !s.failOpenIDs[key] {
			if out := emberArguments(e.Arguments, call.params); out != e.Arguments {
				b, _ = setJSONValueBytes(b, "arguments", out)
			}
		}
		s.release(key, e.OutputIndex)
	case "response.output_item.done":
		if s.ignoredCall(e.Item.ID, e.OutputIndex, true) {
			return b
		}
		key := s.key(e.Item.ID, e.OutputIndex)
		call := s.active[key]
		if call != nil {
			defer s.release(key, e.OutputIndex)
		}
		if s.failOpenIDs[key] || (call != nil && call.aborted) || (call == nil && s.failOpenAllCompleted) {
			return b
		}
		if a, z, ok := emberField(b, 0, len(b), "item"); ok {
			if x, y, repl, changed := emberItemEdit(b, a, z, nil); changed {
				out := append([]byte(nil), b[:x]...)
				out = append(out, repl...)
				return append(out, b[y:]...)
			}
		}
	case "response.completed", "response.done":
		if !s.failOpenAllCompleted {
			return emberResponse(b, true, func(id string) bool { return s.failOpenIDs[id] })
		}
	}
	return b
}

// emberArgScanner retains only a bounded key and a single bounded number.
type emberArgScanner struct {
	params                            []string
	mode                              byte
	depth                             int
	quoted, escape, selected, aborted bool
	continueAfterOverflow             bool
	key, number                       []byte
}

func (s *emberArgScanner) feed(in string) string {
	if s.aborted {
		return in
	}
	var out strings.Builder
	for i := 0; i < len(in); i++ {
		c := in[i]
		if s.mode == 'o' {
			if (c >= '0' && c <= '9') || c == '-' || c == '+' || c == '.' || c == 'e' || c == 'E' {
				_ = out.WriteByte(c)
				continue
			}
			s.mode = 'a'
			i--
			continue
		}
		if s.mode == 'n' {
			if (c >= '0' && c <= '9') || c == '-' || c == '+' || c == '.' || c == 'e' || c == 'E' {
				if len(s.number) == maxNumericTokenBytes {
					_, _ = out.Write(s.number)
					if s.continueAfterOverflow {
						_ = out.WriteByte(c)
						s.number = nil
						s.mode = 'o'
						continue
					}
					_, _ = out.WriteString(in[i:])
					s.number = nil
					s.aborted = true
					return out.String()
				}
				s.number = append(s.number, c)
				continue
			}
			value := string(s.number)
			if n, ok := emberInteger(value); ok {
				value = n
			}
			_, _ = out.WriteString(value)
			s.number = nil
			s.mode = 'a'
			i--
			continue
		}
		if s.mode == 'v' && s.selected && (c == '-' || c >= '0' && c <= '9') {
			s.mode = 'n'
			s.number = append(s.number[:0], c)
			continue
		}
		_ = out.WriteByte(c)
		switch s.mode {
		case 0:
			if c == '{' {
				s.mode = 'k'
			} else if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
				s.aborted = true
			}
		case 'k':
			switch c {
			case '"':
				s.mode = 'K'
				s.key = s.key[:0]
				s.escape = false
			case '}':
				s.mode = 'z'
			}
		case 'K':
			if len(s.key) < 128 {
				s.key = append(s.key, c)
			}
			if s.escape {
				s.escape = false
			} else if c == '\\' {
				s.escape = true
			} else if c == '"' {
				var k string
				s.selected = false
				raw := append([]byte{'"'}, s.key...)
				if json.Unmarshal(raw, &k) == nil {
					for _, p := range s.params {
						if k == p {
							s.selected = true
							break
						}
					}
				}
				s.mode = 'c'
			}
		case 'c':
			if c == ':' {
				s.mode = 'v'
			}
		case 'v':
			if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
				break
			}
			switch c {
			case '"':
				s.mode = 's'
				s.escape = false
			case '{', '[':
				s.mode = 'd'
				s.depth = 1
				s.quoted = false
				s.escape = false
			default:
				s.mode = 'p'
			}
		case 's':
			if s.escape {
				s.escape = false
			} else if c == '\\' {
				s.escape = true
			} else if c == '"' {
				s.mode = 'a'
			}
		case 'd':
			if s.quoted {
				if s.escape {
					s.escape = false
				} else if c == '\\' {
					s.escape = true
				} else if c == '"' {
					s.quoted = false
				}
			} else if c == '"' {
				s.quoted = true
			} else if c == '{' || c == '[' {
				s.depth++
			} else if c == '}' || c == ']' {
				s.depth--
				if s.depth == 0 {
					s.mode = 'a'
				}
			}
		case 'p':
			switch c {
			case ',':
				s.mode = 'k'
			case '}':
				s.mode = 'z'
			}
		case 'a':
			switch c {
			case ',':
				s.mode = 'k'
			case '}':
				s.mode = 'z'
			}
		}
		if s.aborted {
			_, _ = out.WriteString(in[i+1:])
			break
		}
	}
	return out.String()
}
