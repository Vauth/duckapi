package duck

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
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
// runtime with the simulated browser environment from jsenv.js. Each
// solve gets a fresh runtime, so challenge code cannot pollute the
// environment of the next solve through mutated globals or prototypes.
type solver struct{}

func newSolver() (*solver, error) {
	// Validate the embedded environment once at startup.
	vm := goja.New()
	if _, err := vm.RunString(gojaPreamble + jsEnv + solveDriver); err != nil {
		return nil, fmt.Errorf("solver init: %w", err)
	}
	return &solver{}, nil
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

	vm := goja.New()
	if _, err := vm.RunString(gojaPreamble + jsEnv + solveDriver); err != nil {
		return nil, 0, fmt.Errorf("solver init: %w", err)
	}
	timer := time.AfterFunc(60*time.Second, func() { vm.Interrupt("solver timeout") })
	defer timer.Stop()
	defer vm.ClearInterrupt()

	start := time.Now()
	solveFn, ok := goja.AssertFunction(vm.Get("__solve"))
	if !ok {
		return nil, 0, fmt.Errorf("solver entry point missing")
	}
	if _, err := solveFn(goja.Undefined(), vm.ToValue(raw), vm.ToValue(userAgent), vm.ToValue(string(profileJSON))); err != nil {
		return nil, 0, fmt.Errorf("challenge failed: %w", err)
	}
	deadline := start.Add(60 * time.Second)
	for !vm.Get("__done").ToBoolean() {
		if time.Now().After(deadline) {
			return nil, 0, fmt.Errorf("challenge solve timed out")
		}
		if _, err := vm.RunString("void 0"); err != nil {
			return nil, 0, fmt.Errorf("challenge failed: %w", err)
		}
		time.Sleep(time.Millisecond)
	}
	if e := vm.Get("__err"); !goja.IsNull(e) && !goja.IsUndefined(e) {
		return nil, 0, fmt.Errorf("challenge failed: %s", e.String())
	}
	out := vm.Get("__out").String()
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
