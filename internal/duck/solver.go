package duck

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/dop251/goja"
)

//go:embed jsenv.js
var jsEnv string

// gojaPreamble fills the few engine gaps between goja and a browser engine.
// Every shim is installed only when the real API is missing, so behaviour in
// a full engine is unchanged.
const gojaPreamble = `
if (typeof Error.captureStackTrace !== 'function') {
  Error.captureStackTrace = function () {};
}
`

const solveDriver = `
globalThis.__solve = function (raw, ua, profileJson) {
  globalThis.__done = false;
  globalThis.__out = null;
  globalThis.__err = null;
  solveChallenge(raw, ua, JSON.parse(profileJson)).then(function (r) {
    try {
      globalThis.__out = JSON.stringify({
        server_hashes: r.server_hashes,
        client_hashes: (r.client_hashes || []).map(String),
        signals: r.signals || {},
        meta: r.meta || {}
      });
      globalThis.__done = true;
    } catch (e) {
      globalThis.__err = String((e && e.stack) || e);
      globalThis.__done = true;
    }
  }, function (e) {
    globalThis.__err = String((e && e.stack) || e);
    globalThis.__done = true;
  });
};
`

type solveResult struct {
	ServerHashes []string       `json:"server_hashes"`
	ClientHashes []string       `json:"client_hashes"`
	Signals      map[string]any `json:"signals"`
	Meta         map[string]any `json:"meta"`
}

// solver runs the DuckDuckGo challenge JavaScript in an embedded goja
// runtime with the simulated browser environment from jsenv.js. A goja
// runtime is not safe for concurrent use, so solves are serialised.
type solver struct {
	mu sync.Mutex
	vm *goja.Runtime
}

func newSolver() (*solver, error) {
	vm := goja.New()
	if _, err := vm.RunString(gojaPreamble + jsEnv + solveDriver); err != nil {
		return nil, fmt.Errorf("solver init: %w", err)
	}
	return &solver{vm: vm}, nil
}

// solve executes one base64-encoded challenge and returns the payload fields
// plus the measured solve duration in milliseconds (clamped to 15..120,
// matching the browser's reporting range).
func (s *solver) solve(challengeB64, userAgent string, profile map[string]any) (*solveResult, int, error) {
	raw, err := decodeBase64JS(challengeB64)
	if err != nil {
		return nil, 0, fmt.Errorf("challenge decode: %w", err)
	}
	profileJSON, err := json.Marshal(profile)
	if err != nil {
		return nil, 0, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	timer := time.AfterFunc(60*time.Second, func() { s.vm.Interrupt("solver timeout") })
	defer timer.Stop()
	defer s.vm.ClearInterrupt()

	start := time.Now()
	solveFn, ok := goja.AssertFunction(s.vm.Get("__solve"))
	if !ok {
		return nil, 0, fmt.Errorf("solver entry point missing")
	}
	if _, err := solveFn(goja.Undefined(), s.vm.ToValue(raw), s.vm.ToValue(userAgent), s.vm.ToValue(string(profileJSON))); err != nil {
		return nil, 0, fmt.Errorf("challenge failed: %w", err)
	}
	deadline := start.Add(60 * time.Second)
	for !s.vm.Get("__done").ToBoolean() {
		if time.Now().After(deadline) {
			return nil, 0, fmt.Errorf("challenge solve timed out")
		}
		if _, err := s.vm.RunString("void 0"); err != nil {
			return nil, 0, fmt.Errorf("challenge failed: %w", err)
		}
		time.Sleep(time.Millisecond)
	}
	if e := s.vm.Get("__err"); !goja.IsNull(e) && !goja.IsUndefined(e) {
		return nil, 0, fmt.Errorf("challenge failed: %s", e.String())
	}
	out := s.vm.Get("__out").String()
	var result solveResult
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		return nil, 0, fmt.Errorf("challenge returned invalid payload: %w", err)
	}
	if len(result.ClientHashes) == 0 {
		return nil, 0, fmt.Errorf("challenge returned invalid payload")
	}
	ms := int(time.Since(start).Milliseconds())
	if ms < 15 {
		ms = 15
	}
	if ms > 120 {
		ms = 120
	}
	return &result, ms, nil
}

// decodeBase64JS decodes the challenge the way the page's atob-based loader
// sees it: standard base64 of the obfuscated script text.
func decodeBase64JS(s string) (string, error) {
	b, err := base64Decode(strings.TrimSpace(s))
	if err != nil {
		return "", err
	}
	return string(b), nil
}
