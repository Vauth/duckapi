package duck

import (
	"context"
	"net"
	"strings"
	"time"

	http "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"
)

// fallbackDNS serves lookups when the system nameserver is a loopback
// default — the value Go falls back to when no usable resolv.conf exists,
// as on Android/Termux, where nothing answers there.
var fallbackDNS = []string{"1.1.1.1:53", "8.8.8.8:53"}

// dnsDial connects to the configured nameserver, substituting public DNS
// when that server is 127.0.0.1 or ::1.
func dnsDial(ctx context.Context, network, address string) (net.Conn, error) {
	d := net.Dialer{Timeout: 5 * time.Second}
	if host, _, err := net.SplitHostPort(address); err == nil && (host == "127.0.0.1" || host == "::1") {
		for _, srv := range fallbackDNS {
			if conn, err := d.DialContext(ctx, network, srv); err == nil {
				return conn, nil
			}
		}
	}
	return d.DialContext(ctx, network, address)
}

var dnsResolver = &net.Resolver{PreferGo: true, Dial: dnsDial}

// newTransport builds the transport for one session: a Chrome-profile TLS
// client with its own empty cookie jar.
func newTransport(proxy string) (tls_client.HttpClient, error) {
	options := []tls_client.HttpClientOption{
		tls_client.WithTimeoutSeconds(300),
		tls_client.WithClientProfile(profiles.Chrome_131),
		tls_client.WithCookieJar(tls_client.NewCookieJar()),
		tls_client.WithDialer(net.Dialer{Timeout: 30 * time.Second, Resolver: dnsResolver}),
	}
	if proxy != "" {
		options = append(options, tls_client.WithProxyUrl(proxy))
	}
	hc, err := tls_client.NewHttpClient(tls_client.NewNoopLogger(), options...)
	if err != nil {
		msg := err.Error()
		if proxy != "" {
			msg = strings.ReplaceAll(msg, proxy, "<proxy>")
		}
		return nil, errf("http client: %s", msg)
	}
	return hc, nil
}

func (c *Client) baseHeaders() http.Header {
	h := http.Header{}
	h.Set("User-Agent", c.userAgent)
	h.Set("Accept-Language", "en-US,en;q=0.9")
	h.Set("Referer", Base+"/")
	h.Set("Origin", Base)
	h.Set("sec-ch-ua", secCHUA)
	h.Set("sec-ch-ua-mobile", "?1")
	h.Set("sec-ch-ua-platform", `"Android"`)
	h.Set("sec-fetch-dest", "empty")
	h.Set("sec-fetch-mode", "cors")
	h.Set("sec-fetch-site", "same-origin")
	return h
}

// scrub removes the proxy URL (which may carry credentials) from an
// error message before it can reach a client or a log.
func (c *Client) scrub(msg string) string {
	if c.proxy != "" {
		msg = strings.ReplaceAll(msg, c.proxy, "<proxy>")
	}
	return msg
}

func (c *Client) do(req *http.Request) (*http.Response, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, errWrap(err, "request failed: %s", c.scrub(err.Error()))
	}
	return resp, nil
}

func (c *Client) get(ctx context.Context, url string, headers http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, errf("request build: %v", err)
	}
	req.Header = headers
	return c.do(req)
}
