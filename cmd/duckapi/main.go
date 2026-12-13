// duckapi is an OpenAI-compatible API gateway for Duck.ai in a single Go
// binary: no Node, no Python, no browser. It serves chat completions
// (streaming and tool calling included) and the models endpoints, with a
// terminal dashboard.
package main

import (
	"fmt"
	"os"

	// Embedded root CAs for systems with no usable cert store (Android).
	_ "golang.org/x/crypto/x509roots/fallback"

	"duckapi/internal/config"
	"duckapi/internal/duck"
	"duckapi/internal/openai"
	"duckapi/internal/tui"
)

// version is the duckapi release version. Release builds stamp it from the
// git tag with -ldflags "-X main.version=...".
var version = "1.0.0"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "duckapi:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Parse(os.Args[1:])
	if err != nil {
		return err
	}
	if cfg.Help {
		return nil
	}
	if cfg.Version {
		fmt.Println("duckapi", version, "— https://github.com/Vauth/duckapi")
		return nil
	}
	client, err := duck.New(cfg.Model, cfg.Proxy)
	if err != nil {
		return err
	}
	srv := &openai.Server{Client: client, APIKey: cfg.APIKey, Version: version}
	httpSrv := openai.NewHTTPServer(cfg.Addr(), srv)

	if cfg.NoTUI || !tui.IsTerminal() {
		return tui.RunHeadless(cfg.Addr(), client.Model(), version, srv, httpSrv)
	}
	return tui.Run(cfg.Addr(), client.Model(), version, srv, httpSrv)
}
