package services

import (
	"encoding/json"

	"github.com/aleh/docode-waf/internal/models"
)

func decodeBackends(vhost *models.VHost) {
	_ = json.Unmarshal([]byte(vhost.BackendsJSON), &vhost.Backends)
}

// ProxyLocation is a custom location that forwards to a backend
type ProxyLocation struct {
	Path              string
	Targets           []string
	LoadBalanceMethod string
}

// ListProxyLocations returns the enabled custom locations of a vhost that have a backend
func (s *VHostService) ListProxyLocations(vhostID string) ([]ProxyLocation, error) {
	var rows []struct {
		Path      string `db:"path"`
		ProxyPass string `db:"proxy_pass"`
		Backends  string `db:"backends"`
		Method    string `db:"load_balance_method"`
	}
	err := s.db.Select(&rows, `
		SELECT path, COALESCE(proxy_pass, '') as proxy_pass, COALESCE(backends::text, '[]') as backends,
		       COALESCE(load_balance_method, 'round_robin') as load_balance_method
		FROM vhost_locations WHERE vhost_id = $1 AND enabled = true`, vhostID)
	if err != nil {
		return nil, err
	}

	locations := make([]ProxyLocation, 0, len(rows))
	for _, row := range rows {
		// Several backends take precedence over proxy_pass, as in the Nginx template
		var targets []string
		_ = json.Unmarshal([]byte(row.Backends), &targets)
		if len(targets) == 0 && row.ProxyPass != "" {
			targets = []string{row.ProxyPass}
		}
		if len(targets) > 0 {
			locations = append(locations, ProxyLocation{Path: row.Path, Targets: targets, LoadBalanceMethod: row.Method})
		}
	}
	return locations, nil
}
