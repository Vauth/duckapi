// Package config holds the command-line configuration for the duckapi server.
package config

import (
	"flag"
	"fmt"
)

// Config is the resolved server configuration.
type Config struct {
	Host    string
	Port    int
	Model   string
	Proxy   string
	APIKey  string
	NoTUI   bool
	Version bool
}

// Addr returns the listen address.
func (c *Config) Addr() string { return fmt.Sprintf("%s:%d", c.Host, c.Port) }

// Parse reads flags from args (os.Args[1:] in production).
func Parse(args []string) (*Config, error) {
	cfg := &Config{}
	fs := flag.NewFlagSet("duckapi", flag.ContinueOnError)
	fs.StringVar(&cfg.Host, "host", "127.0.0.1", "listen host")
	fs.IntVar(&cfg.Port, "port", 8080, "listen port")
	fs.StringVar(&cfg.Model, "model", "", "default Duck.ai model (default gpt-6-luna)")
	fs.StringVar(&cfg.Proxy, "proxy", "", "proxy URL for all upstream requests (http, https or socks5)")
	fs.StringVar(&cfg.APIKey, "api-key", "", "when set, clients must send this key as a Bearer token")
	fs.BoolVar(&cfg.NoTUI, "no-tui", false, "disable the terminal UI and log to stdout")
	fs.BoolVar(&cfg.Version, "version", false, "print version and exit")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "duckapi — an OpenAI-compatible API for Duck.ai, in one Go binary\n\nUsage:\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if cfg.Port < 1 || cfg.Port > 65535 {
		return nil, fmt.Errorf("invalid port %d", cfg.Port)
	}
	return cfg, nil
}
