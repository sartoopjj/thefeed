package client

import (
	"context"
	"encoding/binary"
	"fmt"
	"math/rand"
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/miekg/dns"

	"github.com/sartoopjj/thefeed/internal/protocol"
)

// ScannerState represents the current state of the scanner.
type ScannerState string

const (
	ScannerIdle    ScannerState = "idle"
	ScannerRunning ScannerState = "running"
	ScannerPaused  ScannerState = "paused"
	ScannerDone    ScannerState = "done"
)

// ScannerConfig holds the configuration for a resolver scan.
type ScannerConfig struct {
	// Targets is a list of IPs, domains, or CIDRs to scan.
	Targets []string `json:"targets"`
	// MaxIPs limits how many IPs to scan from the expanded list (0 = all).
	MaxIPs int `json:"maxIPs"`
	// RateLimit is the concurrent probe limit (default 50).
	RateLimit int `json:"rateLimit"`
	// Timeout is the per-probe timeout in seconds (default 10).
	Timeout float64 `json:"timeout"`
	// ExpandSubnet: if true, when a working resolver is found, also scan its /24.
	ExpandSubnet bool `json:"expandSubnet"`
	// QueryMode is "single" or "double".
	QueryMode string `json:"queryMode"`
	// Domain is the thefeed server domain.
	Domain string `json:"domain"`
	// Passphrase is the encryption key.
	Passphrase string `json:"passphrase"`
}

// ScannerResult represents a single working resolver found by the scanner.
type ScannerResult struct {
	IP        string  `json:"ip"`
	LatencyMs float64 `json:"latencyMs"` // milliseconds
	FoundAt   int64   `json:"foundAt"`   // unix timestamp
}

// ScannerProgress holds the current progress of the scanner.
type ScannerProgress struct {
	State     ScannerState    `json:"state"`
	Total     int             `json:"total"`
	Scanned   int             `json:"scanned"`
	Found     int             `json:"found"`
	Results   []ScannerResult `json:"results"`
	Error     string          `json:"error,omitempty"`
	StartedAt int64           `json:"startedAt,omitempty"`
}

// ResolverScanner scans IP ranges to find working DNS resolvers for thefeed.
type ResolverScanner struct {
	mu       sync.Mutex
	state    ScannerState
	ctx      context.Context    // main scan context
	cancel   context.CancelFunc // cancels the main scan context
	resumeCh chan struct{}
	logMu    sync.RWMutex
	logFunc  LogFunc
	// Tests supply an offline probe before Start.
	probe func(context.Context, string) (time.Duration, bool)

	// probeCtx is a child of ctx that is cancelled on pause/stop to abort
	// in-flight DNS exchanges immediately. Recreated on resume.
	probeCtx    context.Context
	probeCancel context.CancelFunc

	// Published as one snapshot under mu, including the final result.
	total, scanned int
	results        []ScannerResult
	startedAt      int64
	debug          atomic.Bool
}

func (rs *ResolverScanner) SetDebug(v bool) { rs.debug.Store(v) }

func NewResolverScanner() *ResolverScanner { return &ResolverScanner{state: ScannerIdle} }

func (rs *ResolverScanner) SetLogFunc(fn LogFunc) {
	rs.logMu.Lock()
	rs.logFunc = fn
	rs.logMu.Unlock()
}

// State returns the current scanner state.
func (rs *ResolverScanner) State() ScannerState {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.state
}

// Progress returns the current scan progress.
func (rs *ResolverScanner) Progress() ScannerProgress {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	results := make([]ScannerResult, len(rs.results))
	copy(results, rs.results)
	return ScannerProgress{State: rs.state, Total: rs.total, Scanned: rs.scanned, Found: len(results), Results: results, StartedAt: rs.startedAt}
}

// Start begins scanning with the given config.
func (rs *ResolverScanner) Start(cfg ScannerConfig) error {
	rs.mu.Lock()
	if rs.state == ScannerRunning || rs.state == ScannerPaused {
		rs.mu.Unlock()
		return fmt.Errorf("scanner already running")
	}

	// Match the maximum concurrency offered by the scanner UI.
	if cfg.RateLimit > 500 {
		rs.mu.Unlock()
		return fmt.Errorf("scanner concurrency exceeds 500")
	}
	// Derive keys.
	qk, rk, err := protocol.DeriveKeys(cfg.Passphrase)
	if err != nil {
		rs.mu.Unlock()
		return fmt.Errorf("invalid passphrase: %w", err)
	}

	// Parse query mode.
	queryMode := protocol.QuerySingleLabel
	if cfg.QueryMode == "double" {
		queryMode = protocol.QueryMultiLabel
	}

	// Expand targets to IPs.
	ips, err := expandTargets(cfg.Targets)
	if err != nil {
		rs.mu.Unlock()
		return fmt.Errorf("expand targets: %w", err)
	}
	if len(ips) == 0 {
		rs.mu.Unlock()
		return fmt.Errorf("no IPs to scan")
	}

	// Shuffle IPs.
	rand.Shuffle(len(ips), func(i, j int) { ips[i], ips[j] = ips[j], ips[i] })

	// Apply maxIPs limit.
	if cfg.MaxIPs > 0 && cfg.MaxIPs < len(ips) {
		ips = ips[:cfg.MaxIPs]
	}

	// Set defaults.
	rateLimit := cfg.RateLimit
	if rateLimit <= 0 {
		rateLimit = 50
	}
	timeout := time.Duration(cfg.Timeout * float64(time.Second))
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	domain := strings.TrimSuffix(cfg.Domain, ".")

	// Reset state.
	ctx, cancel := context.WithCancel(context.Background())
	rs.ctx = ctx
	rs.cancel = cancel
	rs.probeCtx, rs.probeCancel = context.WithCancel(ctx)
	rs.resumeCh = nil
	rs.state = ScannerRunning
	rs.total, rs.scanned = len(ips), 0
	rs.results = nil
	rs.startedAt = time.Now().Unix()
	probe := rs.probe
	if probe == nil {
		probe = func(ctx context.Context, ip string) (time.Duration, bool) {
			return rs.probeResolver(ctx, ip, qk, rk, domain, queryMode, timeout)
		}
	}
	rs.mu.Unlock()

	rs.log("SCANNER_START %d", len(ips))
	rs.log("Scanner started: probing %d IPs (concurrency=%d, timeout=%.0fs)", len(ips), rateLimit, timeout.Seconds())

	go rs.runScan(ctx, ips, rateLimit, cfg.ExpandSubnet, cfg.MaxIPs, probe)
	return nil
}

// Stop stops the scanner.
func (rs *ResolverScanner) Stop() {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.probeCancel != nil {
		rs.probeCancel() // cancel in-flight probes immediately
	}
	if rs.cancel != nil {
		rs.cancel()
	}
	rs.state = ScannerDone
}

// Pause pauses the scanner.
func (rs *ResolverScanner) Pause() {
	rs.mu.Lock()
	if rs.state == ScannerRunning {
		rs.state = ScannerPaused
		if rs.probeCancel != nil {
			rs.probeCancel() // cancel in-flight probes immediately
		}
		rs.resumeCh = make(chan struct{})
		rs.mu.Unlock()
		rs.log("Scanner paused")
		return
	}
	rs.mu.Unlock()
}

// Resume resumes the scanner from pause.
func (rs *ResolverScanner) Resume() {
	rs.mu.Lock()
	if rs.state == ScannerPaused {
		rs.state = ScannerRunning
		// Recreate probe context so new probes can proceed.
		rs.probeCtx, rs.probeCancel = context.WithCancel(rs.ctx)
		close(rs.resumeCh) // signal resume
		rs.mu.Unlock()
		rs.log("Scanner resumed")
		return
	}
	rs.mu.Unlock()
}

// A batch is complete only after its workers have published all their
// results. The dispatcher alone closes the input, including on cancellation.
func (rs *ResolverScanner) runScan(ctx context.Context, ips []string, limit int, expand bool, maxIPs int, probe func(context.Context, string) (time.Duration, bool)) {
	runBatch := func(dispatch func(chan<- string)) {
		jobs := make(chan string, limit)
		var workers sync.WaitGroup
		for range limit {
			workers.Go(func() {
				for ip := range jobs {
					if !rs.runOne(ctx, ip, probe) {
						return
					}
				}
			})
		}
		dispatch(jobs)
		close(jobs)
		workers.Wait()
	}
	runBatch(func(jobs chan<- string) {
		for _, ip := range ips {
			select {
			case jobs <- ip:
			case <-ctx.Done():
				return
			}
		}
	})
	if expand && ctx.Err() == nil && (maxIPs <= 0 || len(ips) < maxIPs) {
		if !rs.lockRunning(ctx) {
			return
		}
		primary := rs.results // Only appended to until the second batch finishes.
		rs.mu.Unlock()
		if len(primary) > 0 {
			known := make(map[string]bool, len(ips))
			for _, ip := range ips {
				known[ip] = true
			}
			expanded := make(map[string]bool)
			runBatch(func(jobs chan<- string) {
				for _, result := range primary {
					if ctx.Err() != nil {
						return
					}
					rs.expandSubnetOf(ctx, result.IP, known, expanded, maxIPs, jobs)
				}
			})
		}
	}
	if !rs.lockRunning(ctx) {
		return
	}
	sort.Slice(rs.results, func(i, j int) bool { return rs.results[i].LatencyMs < rs.results[j].LatencyMs })
	total, scanned, found := rs.total, rs.scanned, len(rs.results)
	rs.cancel()
	rs.state = ScannerDone
	rs.mu.Unlock()
	rs.log("SCANNER_DONE %d/%d found=%d", scanned, total, found)
	rs.log("Scanner finished: %d/%d scanned, %d working resolvers found", scanned, total, found)
}

// lockRunning returns with mu held on success. A pause can happen while
// a reply is in flight, between batches, or immediately before completion.
func (rs *ResolverScanner) lockRunning(ctx context.Context) bool {
	for {
		rs.mu.Lock()
		if ctx.Err() != nil || rs.ctx != ctx {
			rs.mu.Unlock()
			return false
		}
		if rs.state == ScannerRunning {
			return true
		}
		resume := rs.resumeCh
		rs.mu.Unlock()
		select {
		case <-resume:
		case <-ctx.Done():
			return false
		}
	}
}

// Retrying a paused probe must not count it twice. A stopped run may
// finish an exchange after a restart, but cannot publish into the new run.
func (rs *ResolverScanner) runOne(ctx context.Context, ip string, probe func(context.Context, string) (time.Duration, bool)) bool {
	for {
		if !rs.lockRunning(ctx) {
			return false
		}
		pCtx := rs.probeCtx
		rs.mu.Unlock()
		latency, ok := probe(pCtx, ip)
		if !rs.lockRunning(ctx) {
			return false
		}
		if !ok && pCtx.Err() != nil {
			rs.mu.Unlock()
			continue
		}
		rs.scanned++
		if ok {
			rs.results = append(rs.results, ScannerResult{IP: ip, LatencyMs: float64(latency.Milliseconds()), FoundAt: time.Now().Unix()})
		}
		scanned, total, found := rs.scanned, rs.total, len(rs.results)
		rs.mu.Unlock()
		if scanned%100 == 0 || scanned == total {
			rs.log("SCANNER_PROGRESS %d/%d found=%d", scanned, total, found)
		}
		if ok {
			rs.log("Scanner: resolver OK %s (%.0fms)", ip, float64(latency.Milliseconds()))
		}
		return true
	}
}

func (rs *ResolverScanner) expandSubnetOf(ctx context.Context, foundIP string, known, expanded map[string]bool, maxIPs int, ipCh chan<- string) {
	ip := net.ParseIP(foundIP)
	if ip == nil {
		return
	}
	ip = ip.To4()
	if ip == nil {
		return // skip IPv6
	}

	// Get the /24 prefix.
	prefix := fmt.Sprintf("%d.%d.%d", ip[0], ip[1], ip[2])

	if expanded[prefix] {
		return
	}
	expanded[prefix] = true

	// Generate all /24 IPs that aren't in the known set.
	var newIPs []string
	for i := 1; i < 255; i++ {
		candidate := fmt.Sprintf("%s.%d", prefix, i)
		addr := candidate + ":53"
		if !known[candidate] && !known[addr] {
			newIPs = append(newIPs, candidate)
		}
	}

	if len(newIPs) == 0 {
		return
	}

	if !rs.lockRunning(ctx) {
		return
	}
	if maxIPs > 0 && len(newIPs) > maxIPs-rs.total {
		newIPs = newIPs[:maxIPs-rs.total]
	}
	rs.total += len(newIPs)
	rs.mu.Unlock()
	if len(newIPs) == 0 {
		return
	}
	rs.log("Scanner: expanding /24 of %s — scanning %d additional IPs", foundIP, len(newIPs))

	for _, newIP := range newIPs {
		if ctx.Err() != nil {
			break
		}
		select {
		case ipCh <- newIP:
		case <-ctx.Done():
			return
		}
	}
}

func (rs *ResolverScanner) probeResolver(ctx context.Context, ip string, qk, rk [protocol.KeySize]byte, domain string, queryMode protocol.QueryEncoding, timeout time.Duration) (time.Duration, bool) {
	resolver := ip
	if !strings.Contains(resolver, ":") {
		resolver += ":53"
	}

	qname, err := protocol.EncodeQuery(qk, protocol.MetadataChannel, 0, domain, queryMode)
	if err != nil {
		if rs.debug.Load() {
			rs.log("[debug] scanner probe %s: encode error: %v", ip, err)
		}
		return 0, false
	}

	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	c := &dns.Client{Timeout: timeout, Net: "udp"}
	m := new(dns.Msg)
	m.SetQuestion(dns.Fqdn(qname), dns.TypeTXT)
	m.RecursionDesired = true
	m.SetEdns0(4096, false)

	if rs.debug.Load() {
		rs.log("[debug] scanner query %s qname=%s", ip, qname)
	}

	start := time.Now()
	// ExchangeContext alone only sets a deadline on an established
	// socket. Interrupt a blocked read immediately on pause or stop.
	conn, err := c.DialContext(probeCtx, resolver)
	if err != nil {
		return 0, false
	}
	defer conn.Close()
	interrupt := context.AfterFunc(probeCtx, func() { _ = conn.Close() })
	defer interrupt()
	resp, _, err := c.ExchangeWithConnContext(probeCtx, m, conn)
	latency := time.Since(start)

	if err != nil || resp == nil {
		if rs.debug.Load() {
			rs.log("[debug] scanner probe %s: err=%v latency=%s", ip, err, latency)
		}
		return 0, false
	}

	for _, ans := range resp.Answer {
		if txt, ok := ans.(*dns.TXT); ok {
			encoded := strings.Join(txt.Txt, "")
			_, decErr := protocol.DecodeResponse(rk, encoded)
			if decErr == nil {
				if rs.debug.Load() {
					rs.log("[debug] scanner probe %s: OK latency=%s", ip, latency)
				}
				return latency, true
			}
			if rs.debug.Load() {
				rs.log("[debug] scanner probe %s: decode failed: %v", ip, decErr)
			}
		}
	}
	if rs.debug.Load() {
		rs.log("[debug] scanner probe %s: no valid TXT record (answers=%d)", ip, len(resp.Answer))
	}
	return 0, false
}

func (rs *ResolverScanner) log(format string, args ...any) {
	rs.logMu.RLock()
	fn := rs.logFunc
	rs.logMu.RUnlock()
	if fn != nil {
		fn(fmt.Sprintf(format, args...))
	}
}

// expandTargets expands a list of IPs, domains, and CIDRs into individual IP strings.
func expandTargets(targets []string) ([]string, error) {
	var result []string
	seen := make(map[string]bool)

	for _, target := range targets {
		target = strings.TrimSpace(target)
		if target == "" {
			continue
		}

		// Try as CIDR.
		if strings.Contains(target, "/") {
			ips, err := expandCIDR(target)
			if err != nil {
				return nil, fmt.Errorf("invalid CIDR %q: %w", target, err)
			}
			for _, ip := range ips {
				if !seen[ip] {
					seen[ip] = true
					result = append(result, ip)
				}
			}
			continue
		}

		// Try as IP.
		if ip := net.ParseIP(target); ip != nil {
			s := ip.String()
			if !seen[s] {
				seen[s] = true
				result = append(result, s)
			}
			continue
		}

		// Try as IP:port (e.g. "1.2.3.4:53").
		if host, _, splitErr := net.SplitHostPort(target); splitErr == nil {
			if ip := net.ParseIP(host); ip != nil {
				s := ip.String()
				if !seen[s] {
					seen[s] = true
					result = append(result, s)
				}
				continue
			}
		}

		// Try as domain — resolve to IPs.
		addrs, err := net.LookupHost(target)
		if err != nil {
			return nil, fmt.Errorf("cannot resolve %q: %w", target, err)
		}
		for _, addr := range addrs {
			if !seen[addr] {
				seen[addr] = true
				result = append(result, addr)
			}
		}
	}

	return result, nil
}

// expandCIDR expands a CIDR to individual IP addresses, skipping network and broadcast
// addresses for IPv4 networks larger than /31.
func expandCIDR(cidr string) ([]string, error) {
	_, network, err := net.ParseCIDR(cidr)
	if err != nil {
		return nil, err
	}

	mask := network.Mask
	ones, bits := mask.Size()

	// Bound each range to 65536 addresses before materializing it.
	if bits == 128 && ones < 112 {
		return nil, fmt.Errorf("CIDR %s is too large (minimum /112)", cidr)
	}
	if bits == 32 && ones < 16 {
		return nil, fmt.Errorf("CIDR %s is too large (minimum /16)", cidr)
	}

	var ips []string
	ip := make(net.IP, len(network.IP))
	copy(ip, network.IP)

	for {
		if !network.Contains(ip) {
			break
		}
		// Skip network and broadcast addresses for networks > /31.
		if bits == 32 && ones < 31 {
			// Check if it's the network address (all host bits zero)
			// or broadcast address (all host bits one).
			hostBits := bits - ones
			if hostBits > 1 {
				ipInt := ipToUint32(ip.To4())
				netInt := ipToUint32(network.IP.To4())
				hostMask := uint32((1 << hostBits) - 1)
				hostPart := ipInt - netInt
				if hostPart == 0 || hostPart == hostMask {
					incrementIP(ip)
					continue
				}
			}
		}
		ips = append(ips, ip.String())
		incrementIP(ip)
	}

	return ips, nil
}

func incrementIP(ip net.IP) {
	for j := len(ip) - 1; j >= 0; j-- {
		ip[j]++
		if ip[j] > 0 {
			break
		}
	}
}

func ipToUint32(ip net.IP) uint32 {
	return binary.BigEndian.Uint32(ip[:4])
}
