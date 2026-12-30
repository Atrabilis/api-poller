package extract

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

type segment struct {
	key      string
	hasIndex bool
	index    int
}

func Resolve(root any, path string) (any, error) {
	segments, err := parsePath(path)
	if err != nil {
		return nil, err
	}

	current := root
	for _, seg := range segments {
		if seg.key == "" { // "$[0]": the document itself is an array
			current, err = element(current, path, "$", seg.index)
			if err != nil {
				return nil, err
			}
			continue
		}

		obj, ok := current.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("path %q expected object before key %q", path, seg.key)
		}

		next, ok := obj[seg.key]
		if !ok {
			return nil, fmt.Errorf("path %q missing key %q", path, seg.key)
		}

		if seg.hasIndex {
			next, err = element(next, path, seg.key, seg.index)
			if err != nil {
				return nil, err
			}
		}

		current = next
	}

	return current, nil
}

func element(value any, path, key string, index int) (any, error) {
	arr, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("path %q key %q is not an array", path, key)
	}
	if index < 0 || index >= len(arr) {
		return nil, fmt.Errorf("path %q index %d out of range", path, index)
	}
	return arr[index], nil
}

// RawItems returns the items of a JSON body as received, in the order
// ResolveItems returns them.
func RawItems(body []byte, path string) ([]json.RawMessage, error) {
	segments, err := parsePath(path)
	if err != nil {
		return nil, err
	}
	current := json.RawMessage(body)
	for _, seg := range segments {
		if seg.key != "" {
			var obj map[string]json.RawMessage
			if err := json.Unmarshal(current, &obj); err != nil {
				return nil, fmt.Errorf("path %q expected object before key %q", path, seg.key)
			}
			next, ok := obj[seg.key]
			if !ok {
				return nil, fmt.Errorf("path %q missing key %q", path, seg.key)
			}
			current = next
		}
		if seg.hasIndex {
			var arr []json.RawMessage
			if err := json.Unmarshal(current, &arr); err != nil || seg.index < 0 || seg.index >= len(arr) {
				return nil, fmt.Errorf("path %q has no index %d", path, seg.index)
			}
			current = arr[seg.index]
		}
	}
	var items []json.RawMessage
	if err := json.Unmarshal(current, &items); err != nil {
		return nil, fmt.Errorf("items_path %q did not resolve to an array", path)
	}
	return items, nil
}

func ResolveItems(root any, path string) ([]any, error) {
	if strings.TrimSpace(path) == "" {
		return []any{root}, nil
	}

	value, err := Resolve(root, path)
	if err != nil {
		return nil, err
	}

	items, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("items_path %q did not resolve to an array", path)
	}

	return items, nil
}

func parsePath(path string) ([]segment, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, fmt.Errorf("empty path")
	}

	trimmed = strings.TrimPrefix(trimmed, "$")
	trimmed = strings.TrimPrefix(trimmed, ".")
	if trimmed == "" {
		return nil, nil
	}

	rawSegments := strings.Split(trimmed, ".")
	segments := make([]segment, 0, len(rawSegments))
	for i, raw := range rawSegments {
		if raw == "" {
			continue
		}

		seg := segment{key: raw}
		if open := strings.Index(raw, "["); open >= 0 {
			close := strings.Index(raw, "]")
			if close < 0 || close < open {
				return nil, fmt.Errorf("invalid path segment %q", raw)
			}
			seg.key = raw[:open]
			indexValue := raw[open+1 : close]
			index, err := strconv.Atoi(indexValue)
			if err != nil {
				return nil, fmt.Errorf("invalid array index %q in segment %q", indexValue, raw)
			}
			seg.hasIndex = true
			seg.index = index
		}

		// Only the document itself can be indexed without a key: "$[0].items".
		if seg.key == "" && (i > 0 || !seg.hasIndex) {
			return nil, fmt.Errorf("invalid path segment %q", raw)
		}
		segments = append(segments, seg)
	}

	return segments, nil
}
