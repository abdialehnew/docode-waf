package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aleh/docode-waf/internal/config"
	"github.com/aleh/docode-waf/internal/models"
)

func server(t *testing.T, name string) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, name+" "+r.URL.RequestURI())
	}))
	t.Cleanup(s.Close)
	return s
}

func get(rp *ReverseProxy, path string) (int, string) {
	w := httptest.NewRecorder()
	rp.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://shop.test"+path, nil))
	return w.Code, w.Body.String()
}

func load(backends ...string) *ReverseProxy {
	rp := NewReverseProxy(&config.Config{}, nil)
	rp.LoadVHosts([]*models.VHost{{Domain: "shop.test", Enabled: true, BackendURL: backends[0], Backends: backends[1:]}})
	return rp
}

func TestRoundRobinUsesEveryBackend(t *testing.T) {
	a, b := server(t, "a"), server(t, "b")
	rp := load(a.URL, b.URL)
	var got string
	for range 4 {
		_, body := get(rp, "/")
		got += body[:1]
	}
	if got != "abab" {
		t.Fatalf("got %q, want abab", got)
	}
}

func TestUnreachableBackendIsSkipped(t *testing.T) {
	a, dead := server(t, "a"), server(t, "dead")
	dead.Close()
	rp := load(dead.URL, a.URL)
	for range 3 {
		if code, body := get(rp, "/"); code != 200 || body[:1] != "a" {
			t.Fatalf("got %d %q", code, body)
		}
	}
}

func TestLocationsFollowNginxOrderAndRewrite(t *testing.T) {
	root, shop, api := server(t, "root"), server(t, "shop"), server(t, "api")
	rp := load(root.URL)
	rp.sites["shop.test"] = append(rp.sites["shop.test"],
		rp.newRoute("/shop", []string{shop.URL}, ""),
		rp.newRoute("~* ^/api/", []string{api.URL}, ""))

	for path, want := range map[string]string{
		"/":              "root /",
		"/shop":          "shop /",
		"/shop/item?x=1": "shop /item?x=1",
		"/API/users":     "api /API/users",
	} {
		if _, body := get(rp, path); body != want {
			t.Errorf("%s: got %q, want %q", path, body, want)
		}
	}
}
