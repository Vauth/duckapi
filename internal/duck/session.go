package duck

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
)

var (
	reVersionTag = regexp.MustCompile(`data-version-tag="([^"]+)"`)
	reVersionSHA = regexp.MustCompile(`data-version-sha="([^"]+)"`)
	reBundle     = regexp.MustCompile(`entry\.duckai\.[a-f0-9]+\.js`)
	reCSP        = regexp.MustCompile(`default-src[^"\\]*`)
	reSandbox    = regexp.MustCompile(`allow-scripts[^"\\]*`)
)

// warmup reads the live front-end version and the challenge environment
// strings from the site's own bundle. Failures are non-fatal: the values
// have working defaults, and a later session reset re-reads them.
func (c *Client) warmup(ctx context.Context) {
	if c.feVersion != "" {
		return
	}
	h := c.baseHeaders()
	h.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	h.Set("sec-fetch-dest", "document")
	h.Set("sec-fetch-mode", "navigate")
	h.Set("sec-fetch-site", "none")
	resp, err := c.get(ctx, Base+"/", h)
	if err != nil {
		return
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	resp.Body.Close()
	if err != nil {
		return
	}
	html := string(body)
	if m := reVersionTag.FindStringSubmatch(html); m != nil {
		if s := reVersionSHA.FindStringSubmatch(html); s != nil {
			c.feVersion = m[1] + "-" + s[1]
		}
	}
	if b := reBundle.FindString(html); b != "" {
		c.bundle = b
	}

	h = c.baseHeaders()
	h.Set("Accept", "*/*")
	h.Set("sec-fetch-dest", "script")
	h.Set("sec-fetch-mode", "no-cors")
	h.Set("sec-fetch-site", "same-origin")
	resp, err = c.get(ctx, Base+"/dist/duckai-dist/"+c.bundle, h)
	if err != nil {
		return
	}
	body, err = io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	resp.Body.Close()
	if err != nil || resp.StatusCode != 200 {
		return
	}
	if m := reCSP.FindString(string(body)); m != "" {
		c.csp = m
	}
	if m := reSandbox.FindString(string(body)); m != "" {
		c.sandbox = m
	}
}

// refresh fetches a fresh challenge from the status endpoint and solves it.
func (c *Client) refresh(ctx context.Context) error {
	if !c.hasJourney {
		c.journeyMs = time.Now().UnixMilli()
		c.hasJourney = true
	}
	h := c.baseHeaders()
	h.Set("x-vqd-accept", "1")
	h.Set("Cache-Control", "no-store")
	h.Set("Accept", "*/*")
	h.Set("x-ddg-journey-id", uuidHex())
	resp, err := c.get(ctx, StatusURL, h)
	if err != nil {
		return err
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return errStatus(resp.StatusCode, "status endpoint returned %d", resp.StatusCode)
	}
	if v := resp.Header.Get("x-vqd-4"); v != "" {
		c.vqd4 = v
	}
	challenge := resp.Header.Get("x-vqd-hash-1")
	if challenge == "" {
		c.hash1 = ""
		return nil
	}
	profile := map[string]any{}
	for k, v := range solverProfileBase {
		profile[k] = v
	}
	if c.feVersion != "" {
		if i := strings.LastIndex(c.feVersion, "-"); i > 0 {
			profile["feTag"] = c.feVersion[:i]
			profile["feSha"] = c.feVersion[i+1:]
		}
	}
	if c.csp != "" {
		profile["csp"] = c.csp
	}
	if c.sandbox != "" {
		profile["sandbox"] = c.sandbox
	}
	result, ms, err := c.solver.solve(challenge, c.userAgent, profile)
	if err != nil {
		return err
	}
	c.solveMs = ms

	clientHashes := make([]string, len(result.ClientHashes))
	for i, x := range result.ClientHashes {
		sum := sha256.Sum256([]byte(x))
		clientHashes[i] = base64.StdEncoding.EncodeToString(sum[:])
	}
	meta := map[string]any{}
	for k, v := range result.Meta {
		meta[k] = v
	}
	meta["origin"] = "https://duck.ai"
	meta["stack"] = "Error\nat l (https://duck.ai/dist/duckai-dist/" + c.bundle +
		":2:2394244)\nat async https://duck.ai/dist/duckai-dist/" + c.bundle + ":2:2028261"
	meta["duration"] = fmt.Sprintf("%d", c.solveMs)
	payload := map[string]any{
		"server_hashes": result.ServerHashes,
		"client_hashes": clientHashes,
		"signals":       result.Signals,
		"meta":          meta,
	}
	raw, err := jsonCompact(payload)
	if err != nil {
		return err
	}
	c.hash1 = base64.StdEncoding.EncodeToString(raw)
	return nil
}

func (c *Client) feSignals() string {
	now := time.Now().UnixMilli()
	start := now
	if c.hasJourney {
		start = c.journeyMs
	}
	end := now - start
	if end < 0 {
		end = 0
	}
	raw, _ := jsonCompact(map[string]any{"start": start, "events": []any{}, "end": end})
	return base64.StdEncoding.EncodeToString(raw)
}

func (c *Client) retryRefresh(ctx context.Context) error {
	c.hash1 = ""
	if c.feVersion == "" {
		c.warmup(ctx)
	}
	return c.refresh(ctx)
}
