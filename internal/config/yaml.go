package config

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// yamlToJSON converts the small YAML subset used by legacy config.yaml files
// (nested maps of scalars, comments, quoted keys/values, `{}`) to JSON.
// It exists only to migrate old installs without pulling a YAML dependency.
func yamlToJSON(data []byte) ([]byte, error) {
	type frame struct {
		indent int
		m      map[string]any
	}
	root := map[string]any{}
	stack := []frame{{indent: -1, m: root}}
	var pendingKey string
	pendingIndent := -1

	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	ln := 0
	for sc.Scan() {
		ln++
		raw := strings.TrimRight(sc.Text(), " \t\r")
		line := stripComment(raw)
		if strings.TrimSpace(line) == "" || strings.TrimSpace(line) == "---" {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		content := strings.TrimSpace(line)
		if strings.HasPrefix(content, "- ") || content == "-" {
			return nil, fmt.Errorf("ligne %d : les listes YAML ne sont pas supportées", ln)
		}
		// A key with an empty value opens a nested map if the next line is deeper.
		if pendingKey != "" {
			parent := stack[len(stack)-1]
			if indent > pendingIndent {
				child := map[string]any{}
				parent.m[pendingKey] = child
				stack = append(stack, frame{indent: indent, m: child})
			} else {
				parent.m[pendingKey] = nil
			}
			pendingKey = ""
		}
		for len(stack) > 1 && indent < stack[len(stack)-1].indent {
			stack = stack[:len(stack)-1]
		}
		key, val, ok := splitKey(content)
		if !ok {
			return nil, fmt.Errorf("ligne %d : clé attendue", ln)
		}
		cur := stack[len(stack)-1].m
		if val == "" {
			pendingKey, pendingIndent = key, indent
			continue
		}
		v := scalar(val)
		if isStringKey(key) {
			if _, isStr := v.(string); !isStr && v != nil {
				v = fmt.Sprint(v)
			}
		}
		cur[key] = v
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if pendingKey != "" {
		stack[len(stack)-1].m[pendingKey] = nil
	}
	return json.Marshal(root)
}

// isStringKey lists config fields that are strings even when written unquoted
// (e.g. `ownerUser: 1000`).
func isStringKey(k string) bool {
	for _, suf := range []string{"User", "Group", "Key", "Url", "Secret", "Root", "Country", "folder", "Schedule"} {
		if strings.HasSuffix(k, suf) {
			return true
		}
	}
	return false
}

func stripComment(s string) string {
	inS, inD := false, false
	for i, r := range s {
		switch r {
		case '\'':
			if !inD {
				inS = !inS
			}
		case '"':
			if !inS {
				inD = !inD
			}
		case '#':
			if !inS && !inD && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
				return s[:i]
			}
		}
	}
	return s
}

func splitKey(s string) (key, val string, ok bool) {
	if s == "" {
		return "", "", false
	}
	if s[0] == '"' || s[0] == '\'' {
		q := s[0]
		end := strings.IndexByte(s[1:], q)
		if end < 0 {
			return "", "", false
		}
		key = s[1 : end+1]
		rest := strings.TrimSpace(s[end+2:])
		if !strings.HasPrefix(rest, ":") {
			return "", "", false
		}
		return key, strings.TrimSpace(rest[1:]), true
	}
	i := strings.Index(s, ": ")
	if i < 0 {
		if strings.HasSuffix(s, ":") {
			return strings.TrimSpace(s[:len(s)-1]), "", true
		}
		return "", "", false
	}
	return strings.TrimSpace(s[:i]), strings.TrimSpace(s[i+2:]), true
}

func scalar(v string) any {
	switch {
	case v == "{}":
		return map[string]any{}
	case v == "[]":
		return []any{}
	case len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"':
		if s, err := strconv.Unquote(v); err == nil {
			return s
		}
		return v[1 : len(v)-1]
	case len(v) >= 2 && v[0] == '\'' && v[len(v)-1] == '\'':
		return strings.ReplaceAll(v[1:len(v)-1], "''", "'")
	}
	switch strings.ToLower(v) {
	case "true", "yes", "on":
		return true
	case "false", "no", "off":
		return false
	case "null", "~":
		return nil
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		return n
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil {
		return f
	}
	return v
}
