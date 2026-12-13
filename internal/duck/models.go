package duck

import (
	"context"
	"encoding/json"
	"io"
)

// Models returns the live model ids offered by the service.
func (c *Client) Models(ctx context.Context) ([]string, error) {
	select {
	case c.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-c.sem }()
	h := c.baseHeaders()
	h.Set("Accept", "application/json")
	resp, err := c.get(ctx, ModelsURL, h)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, errStatus(resp.StatusCode, "models endpoint returned %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, errWrap(err, "models response read: %v", err)
	}
	return parseModelList(body)
}

func parseModelList(body []byte) ([]string, error) {
	var raw any
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, errf("models response: %v", err)
	}
	var items []any
	switch v := raw.(type) {
	case []any:
		items = v
	case map[string]any:
		for _, key := range []string{"models", "data", "results"} {
			if arr, ok := v[key].([]any); ok {
				items = arr
				break
			}
		}
	}
	ids := []string{}
	seen := map[string]bool{}
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for _, item := range items {
		switch v := item.(type) {
		case string:
			add(v)
		case map[string]any:
			for _, key := range []string{"id", "model", "name"} {
				if s, ok := v[key].(string); ok && s != "" {
					add(s)
					break
				}
			}
		}
	}
	if len(ids) == 0 {
		return nil, errf("models response held no model ids")
	}
	return ids, nil
}
