package proxy

// Routing and load balancing live here, behind the WAF checks. Nginx used to do both
// by proxying straight to the backends, which skipped every check.

import (
	"errors"
	"hash/fnv"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/aleh/docode-waf/internal/models"
)

// How long a backend that refused a connection is tried last, like Nginx's fail_timeout
const failTimeout = 30 * time.Second

type backend struct {
	url       *url.URL
	active    atomic.Int64
	downUntil atomic.Int64
}

// balancer is an http.RoundTripper that picks a backend for each request
type balancer struct {
	backends  []*backend
	method    string
	next      atomic.Uint64
	transport http.RoundTripper
}

// order lists the backends to try, preferred first
func (b *balancer) order(req *http.Request) []*backend {
	n := len(b.backends)
	start := 0
	switch b.method {
	case "ip_hash":
		h := fnv.New32a()
		h.Write([]byte(req.Header.Get("X-Real-IP")))
		start = int(h.Sum32() % uint32(n))
	default:
		start = int((b.next.Add(1) - 1) % uint64(n))
	}
	out := make([]*backend, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, b.backends[(start+i)%n])
	}
	now := time.Now().UnixNano()
	sort.SliceStable(out, func(i, j int) bool {
		iDown, jDown := out[i].downUntil.Load() > now, out[j].downUntil.Load() > now
		if iDown != jDown {
			return jDown
		}
		return b.method == "least_conn" && out[i].active.Load() < out[j].active.Load()
	})
	return out
}

func (b *balancer) RoundTrip(req *http.Request) (*http.Response, error) {
	var lastErr error
	for _, target := range b.order(req) {
		out := req.Clone(req.Context())
		out.URL.Scheme = target.url.Scheme
		out.URL.Host = target.url.Host

		target.active.Add(1)
		res, err := b.transport.RoundTrip(out)
		if err == nil {
			// An upgraded connection (WebSocket) needs its body left as it is
			if res.StatusCode == http.StatusSwitchingProtocols {
				target.active.Add(-1)
			} else {
				res.Body = &countedBody{ReadCloser: res.Body, active: &target.active}
			}
			return res, nil
		}
		target.active.Add(-1)
		lastErr = err

		// Retry only when nothing was sent: the connection failed and there is no body to replay
		var opErr *net.OpError
		if !errors.As(err, &opErr) || opErr.Op != "dial" {
			break
		}
		target.downUntil.Store(time.Now().Add(failTimeout).UnixNano())
		if req.Body != nil && req.Body != http.NoBody {
			break
		}
	}
	return nil, lastErr
}

type countedBody struct {
	io.ReadCloser
	active *atomic.Int64
	closed atomic.Bool
}

func (c *countedBody) Close() error {
	if c.closed.CompareAndSwap(false, true) {
		c.active.Add(-1)
	}
	return c.ReadCloser.Close()
}

// route is one Nginx location: the site itself ("/") or a custom location
type route struct {
	modifier string // "", "=", "^~", "~" or "~*"
	prefix   string
	regex    *regexp.Regexp
	proxy    *httputil.ReverseProxy
}

// match picks a route in the order Nginx picks a location. The site's "/" route always matches.
func match(routes []*route, p string) *route {
	var longest *route
	for _, r := range routes {
		switch r.modifier {
		case "=":
			if p == r.prefix {
				return r
			}
		case "", "^~":
			if strings.HasPrefix(p, r.prefix) && (longest == nil || len(r.prefix) > len(longest.prefix)) {
				longest = r
			}
		}
	}
	if longest.modifier != "^~" {
		for _, r := range routes {
			if r.regex != nil && r.regex.MatchString(p) {
				return r
			}
		}
	}
	return longest
}

// cleanPath resolves "." and ".." so that routing sees the same path Nginx matched
func cleanPath(p string) string {
	cleaned := path.Clean("/" + p)
	if strings.HasSuffix(p, "/") && cleaned != "/" {
		cleaned += "/"
	}
	return cleaned
}

func parseBackend(raw string) *url.URL {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil
	}
	return u
}

// newRoute builds the proxy for one location. It returns nil if no backend URL is usable.
func (rp *ReverseProxy) newRoute(location string, rawURLs []string, method string) *route {
	r := &route{prefix: location}
	if modifier, rest, ok := strings.Cut(location, " "); ok {
		r.modifier, r.prefix = modifier, strings.TrimSpace(rest)
	}
	switch r.modifier {
	case "~":
		r.regex, _ = regexp.Compile(r.prefix)
	case "~*":
		r.regex, _ = regexp.Compile("(?i)" + r.prefix)
	}

	b := &balancer{method: method, transport: rp.transport}
	for _, raw := range rawURLs {
		if u := parseBackend(raw); u != nil {
			b.backends = append(b.backends, &backend{url: u})
		}
	}
	if len(b.backends) == 0 {
		return nil
	}

	// A custom location strips its own path, as "rewrite ^<path>/?(.*) /$1" did in Nginx
	var strip *regexp.Regexp
	if location != "/" && r.regex == nil {
		strip, _ = regexp.Compile("^" + r.prefix + "/?(.*)")
	}
	// With one backend, a path in its URL is kept, as before
	base := b.backends[0].url

	r.proxy = &httputil.ReverseProxy{
		Transport:    b,
		ErrorHandler: rp.errorHandler,
		Director: func(req *http.Request) {
			rewritten := false
			if strip != nil {
				if m := strip.FindStringSubmatch(cleanPath(req.URL.Path)); m != nil {
					req.URL.Path, req.URL.RawPath, rewritten = "/"+m[1], "", true
				}
			}
			if len(b.backends) == 1 && base.Path != "" && !rewritten {
				rest := req.URL.Path
				if location != "/" {
					rest = strings.TrimPrefix(rest, r.prefix)
				}
				req.URL.Path = strings.TrimSuffix(base.Path, "/") + "/" + strings.TrimPrefix(rest, "/")
				req.URL.RawPath = ""
			}
			req.Header.Set("X-Forwarded-Host", req.Host)
			req.Header.Set("X-Origin-Host", base.Host)
			// Nginx sets X-Real-IP from the connection. Do not replace it with a value the client can send.
			if req.Header.Get("X-Real-IP") == "" {
				req.Header.Set("X-Real-IP", getClientIP(req))
			}
		},
	}
	return r
}

// LoadVHosts builds the routes of every enabled vhost and swaps them in at once
func (rp *ReverseProxy) LoadVHosts(vhosts []*models.VHost) {
	sites := make(map[string][]*route)
	for _, vhost := range vhosts {
		if !vhost.Enabled {
			continue
		}
		urls := append([]string{vhost.BackendURL}, vhost.Backends...)
		root := rp.newRoute("/", urls, vhost.LoadBalanceMethod)
		if root == nil {
			continue
		}
		routes := []*route{root}

		if rp.vhostService != nil {
			locations, err := rp.vhostService.ListProxyLocations(vhost.ID)
			if err != nil {
				log.Printf("Warning: custom locations of %s not loaded: %v", vhost.Domain, err)
			}
			for _, loc := range locations {
				if r := rp.newRoute(loc.Path, loc.Targets, loc.LoadBalanceMethod); r != nil {
					routes = append(routes, r)
				}
			}
		}
		sites[vhost.Domain] = routes
	}

	rp.mu.Lock()
	rp.sites = sites
	rp.mu.Unlock()
}
