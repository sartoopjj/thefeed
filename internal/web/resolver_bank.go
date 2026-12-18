package web

import (
	"net/netip"
	"strconv"
	"strings"
)

// migrateResolverBank merges per-profile resolvers into the shared bank on first run.
//
// TODO(v1): remove this one-time migration once all clients have upgraded
// past the pre-shared-bank format; it only matters for configs created before
// the resolver bank existed.
func (s *Server) migrateResolverBank() {
	pl, err := s.loadProfiles()
	if err != nil || pl == nil {
		return
	}
	if len(pl.ResolverBank) > 0 {
		return // already migrated
	}
	seen := make(map[string]bool)
	for _, p := range pl.Profiles {
		for _, r := range p.Config.Resolvers {
			addr := r
			if !strings.Contains(addr, ":") {
				addr += ":53"
			}
			if !seen[addr] {
				seen[addr] = true
				pl.ResolverBank = append(pl.ResolverBank, addr)
			}
		}
	}
	if len(pl.ResolverBank) > 0 {
		for i := range pl.Profiles {
			pl.Profiles[i].Config.Resolvers = nil
		}
		_ = s.saveProfiles(pl)
	}
}

// Keep first-seen order and support legacy DNS hostnames as well as IPs.
func resolverAddress(raw string) string {
	raw = strings.TrimSpace(raw)
	if ip, err := netip.ParseAddr(raw); err == nil {
		return netip.AddrPortFrom(ip, 53).String()
	}
	if ap, err := netip.ParseAddrPort(raw); err == nil && ap.Port() != 0 {
		return ap.String()
	}
	host, port, explicit := strings.Cut(raw, ":")
	if !explicit {
		port = "53"
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 || host == "" {
		return ""
	}
	if strings.Trim(host, "0123456789.") == "" {
		if _, err := netip.ParseAddr(host); err != nil {
			return ""
		}
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return ""
		}
	}
	for _, c := range host {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '-') {
			return ""
		}
	}
	return strings.ToLower(host) + ":" + strconv.Itoa(int(n))
}

func mergeResolvers(existing, incoming []string) ([]string, int) {
	seen := make(map[string]bool)
	var out []string
	appendUnique := func(values []string, legacy bool) {
		for _, raw := range values {
			addr := resolverAddress(raw)
			if addr == "" && legacy {
				addr = strings.TrimSpace(raw)
			}
			if addr != "" && !seen[addr] {
				seen[addr] = true
				out = append(out, addr)
			}
		}
	}
	appendUnique(existing, true)
	before := len(out)
	appendUnique(incoming, false)
	return out, len(out) - before
}

func addToBank(pl *ProfileList, resolvers []string) int {
	bank, added := mergeResolvers(pl.ResolverBank, resolvers)
	pl.ResolverBank = bank
	return added
}

// persistResolverScores saves the current fetcher stats to profiles.json.
// Not serialised by profilesMu — initFetcher holds s.mu while calling this,
// and grabbing profilesMu here would risk AB-BA with handlers that take
// profilesMu first. The score map-merge is benign under last-writer-wins.
func (s *Server) persistResolverScores(stats map[string][3]int64) {
	if len(stats) == 0 {
		return
	}
	pl, err := s.loadProfiles()
	if err != nil || pl == nil {
		return
	}
	if pl.ResolverScores == nil {
		pl.ResolverScores = make(map[string]*SavedResolverScore)
	}
	for addr, st := range stats {
		pl.ResolverScores[addr] = &SavedResolverScore{
			Success: st[0],
			Failure: st[1],
			TotalMs: st[2],
		}
	}
	_ = s.saveProfiles(pl)
}

// computeResolverScore mirrors the scoring formula from fetcher.go.
func computeResolverScore(success, failure, totalMs int64) float64 {
	total := success + failure
	if total == 0 {
		return 0.2
	}
	successRate := float64(success) / float64(total)
	var avgMs float64
	if success > 0 {
		avgMs = float64(totalMs) / float64(success)
	} else {
		avgMs = 30000
	}
	score := successRate * successRate / (avgMs/5000.0 + 1.0)
	if score < 0.001 {
		score = 0.001
	}
	return score
}
