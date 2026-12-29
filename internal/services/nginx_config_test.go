package services

import (
	"strings" // Added for strings.Contains
	"testing"

	"github.com/aleh/docode-waf/internal/models"
)

func TestGenerateVHostConfigCustomLocationRewrite(t *testing.T) {
	service := NewNginxConfigService()

	vhost := &models.VHost{
		ID:     "vhost-1",
		Name:   "Test VHost",
		Domain: "example.com",
		Type:   "proxy",
	}

	// Manually construct VHostWithLocations since we are testing GenerateVHostConfigContent directly
	// and we don't have a DB to fetch locations.
	vhostWithLocs := &VHostWithLocations{
		VHost:        vhost,
		UpstreamName: "example_com",
		CustomLocations: []CustomLocation{
			{
				Path:         "/custom",
				HasUpstream:  true,
				UpstreamName: "example_com_loc_custom",
				Backends:     []string{"http://backend:8080"},
			},
		},
	}

	content, err := service.GenerateVHostConfigContent(vhostWithLocs)
	if err != nil {
		t.Fatalf("Failed to generate config: %v", err)
	}

	assertOnlyThroughWAF(t, content)
}

// assertOnlyThroughWAF fails if Nginx would send a request anywhere but the Go service
func assertOnlyThroughWAF(t *testing.T, content string) {
	t.Helper()
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "proxy_pass ") && !strings.HasPrefix(line, "proxy_pass http://waf:") {
			t.Errorf("Nginx would skip the WAF checks: %q\n%s", line, content)
		}
		if strings.HasPrefix(line, "upstream ") {
			t.Errorf("Nginx would balance by itself: %q", line)
		}
	}
}

func TestGenerateVHostConfigNeverBypassesWAF(t *testing.T) {
	service := NewNginxConfigService()

	for name, ssl := range map[string]bool{"http": false, "https": true} {
		t.Run(name, func(t *testing.T) {
			data := service.prepareVHostWithLocations(&models.VHost{
				ID: "vhost-1", Name: "Balanced", Domain: "shop.example.com", Type: "proxy",
				SSLEnabled: ssl, SSLCertificateID: "cert-1",
				BackendURL: "http://backend1:8080", Backends: []string{"http://backend2:9090"},
			})
			data.CustomLocations = []CustomLocation{
				{Path: "/direct", ProxyPass: "http://elsewhere:80"},
				{Path: "/many", HasUpstream: true, UpstreamName: "x", Backends: []string{"backend3:7070"}},
			}

			content, err := service.GenerateVHostConfigContent(data)
			if err != nil {
				t.Fatalf("Failed to generate config: %v", err)
			}
			assertOnlyThroughWAF(t, content)
		})
	}
}

func TestPagesAreNotCachedUnlessAsked(t *testing.T) {
	service := NewNginxConfigService()

	for _, enabled := range []bool{false, true} {
		data := service.prepareVHostWithLocations(&models.VHost{
			Name: "Site", Domain: "site.example.com", Type: "proxy",
			BackendURL: "http://backend:8080", CacheEnabled: enabled,
		})
		content, err := service.GenerateVHostConfigContent(data)
		if err != nil {
			t.Fatalf("Failed to generate config: %v", err)
		}
		root := content[strings.LastIndex(content, "location / {"):]
		if got := strings.Contains(root, "proxy_cache backend_cache"); got != enabled {
			t.Errorf("CacheEnabled=%v, but location / caches=%v", enabled, got)
		}
	}
}
