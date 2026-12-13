// Package config holds the command-line configuration for the duckapi server.
package config

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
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
	Help    bool
}

// Addr returns the listen address.
func (c *Config) Addr() string { return net.JoinHostPort(c.Host, strconv.Itoa(c.Port)) }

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
	// Buffer the flag package output so help lands on stdout while
	// parse errors stay on stderr, and list flags in the --form the
	// README documents.
	var out bytes.Buffer
	fs.SetOutput(&out)
	fs.Usage = func() {
		fmt.Fprintf(&out, "duckapi — an OpenAI-compatible API for Duck.ai, in one Go binary\n\nUsage:\n")
		fs.VisitAll(func(f *flag.Flag) {
			name, usage := flag.UnquoteUsage(f)
			if name != "" {
				fmt.Fprintf(&out, "  --%s %s\n    \t%s", f.Name, name, usage)
			} else {
				fmt.Fprintf(&out, "  --%s\n    \t%s", f.Name, usage)
			}
			if f.DefValue != "" && f.DefValue != "false" && f.DefValue != "0" {
				fmt.Fprintf(&out, " (default %s)", f.DefValue)
			}
			fmt.Fprintln(&out)
		})
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(os.Stdout, out.String())
			return &Config{Help: true}, nil
		}
		fmt.Fprint(os.Stderr, out.String())
		return nil, err
	}
	if fs.NArg() > 0 {
		return nil, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if cfg.Port < 1 || cfg.Port > 65535 {
		return nil, fmt.Errorf("invalid port %d", cfg.Port)
	}
	if cfg.Host == "" {
		return nil, fmt.Errorf("host must not be empty")
	}
	if cfg.APIKey == "" {
		cfg.APIKey = os.Getenv("DUCKAPI_API_KEY")
	}
	if cfg.Proxy != "" {
		u, err := url.Parse(cfg.Proxy)
		if err != nil || u.Host == "" ||
			(u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5") {
			return nil, fmt.Errorf("invalid proxy URL (want http, https or socks5 with a host)")
		}
	}
	return cfg, nil
}
