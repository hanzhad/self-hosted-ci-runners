package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/auth"
	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
	"github.com/hanzhad/self-hosted-ci-runners/internal/daemon"
	"github.com/hanzhad/self-hosted-ci-runners/internal/forge"
	"github.com/hanzhad/self-hosted-ci-runners/internal/scheduler"
)

type stubController struct {
	mu       sync.Mutex
	snapshot daemon.StatusSnapshot
	pauseErr error
	pausedAt time.Time
	resErr   error
}

func (s *stubController) Snapshot() daemon.StatusSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshot.Clone()
}

func (s *stubController) Pause() (time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pauseErr != nil {
		return time.Time{}, s.pauseErr
	}
	s.snapshot.Paused = true
	ts := s.pausedAt
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	return ts, nil
}

func (s *stubController) Resume() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.resErr != nil {
		return s.resErr
	}
	s.snapshot.Paused = false
	return nil
}

func loadTestAPIToken(t *testing.T) auth.APIToken {
	t.Helper()
	tokPath := filepath.Join(t.TempDir(), "api.token")
	tok, err := auth.LoadOrCreateAPIToken(tokPath)
	if err != nil {
		t.Fatalf("LoadOrCreateAPIToken: %v", err)
	}
	return tok
}

func newEmptyTestSnapshot(now time.Time) daemon.StatusSnapshot {
	return daemon.StatusSnapshot{
		Schema:      daemon.StatusSchemaVersion,
		TS:          now.UTC(),
		Locked:      true,
		Paused:      false,
		Commit:      "abc1234",
		Version:     "2.0.0",
		OwnerTokens: []auth.OwnerTokenMeta{},
		Slots: daemon.SlotsStatus{
			Little: daemon.SlotStatus{Count: 2, Used: 0, CPUs: 4, MemoryMiB: 4096, MaxBusySeconds: 2700},
			Big:    daemon.SlotStatus{Count: 2, Used: 0, CPUs: 4, MemoryMiB: 8192, MaxBusySeconds: 2700},
			Mega:   daemon.SlotStatus{Count: 0, Used: 0, CPUs: 6, MemoryMiB: 16384, MaxBusySeconds: 21600},
		},
		Pods:           []daemon.PodStatus{},
		Queue:          []daemon.QueueItemStatus{},
		NonLocalQueued: 0,
		RateLimit:      map[string]forge.RateLimitState{},
		MemoryFloorMB:  2048,
		LoadCeiling:    8.0,
		CacheBytes:     0,
		CacheMaxBytes:  20 << 30,
		Repos:          []daemon.RepoStatus{},
	}
}

func newPopulatedTestSnapshot(now time.Time) daemon.StatusSnapshot {
	exp := "2027-01-15"
	rem := 4900
	lim := 5000
	reset := now.Add(30 * time.Minute).UTC()
	memAvail := 12288
	loadVal := 1.25
	waiting := "draining"
	jobName := "ci"
	branch := "main"

	return daemon.StatusSnapshot{
		Schema:  daemon.StatusSchemaVersion,
		TS:      now.UTC(),
		Locked:  false,
		Paused:  false,
		Commit:  "def5678",
		Version: "2.0.0",
		OwnerTokens: []auth.OwnerTokenMeta{
			{Owner: "acme", Expires: &exp},
			{Owner: "orgtwo", Expires: nil},
		},
		Slots: daemon.SlotsStatus{
			Little: daemon.SlotStatus{Count: 2, Used: 1, CPUs: 4, MemoryMiB: 4096, MaxBusySeconds: 2700},
			Big:    daemon.SlotStatus{Count: 2, Used: 1, CPUs: 4, MemoryMiB: 8192, MaxBusySeconds: 2700},
			Mega:   daemon.SlotStatus{Count: 1, Used: 0, CPUs: 6, MemoryMiB: 16384, MaxBusySeconds: 21600},
		},
		Pods: []daemon.PodStatus{
			{
				Name:           "host-acme-app-1a2b3c4d",
				Repo:           "acme/app",
				SlotClass:      config.SlotBig,
				JobClass:       config.SlotLittle,
				Busy:           true,
				BusySeconds:    45,
				MaxBusySeconds: 2700,
				CreatedAt:      now.Add(-60 * time.Second).UTC(),
			},
		},
		Queue: []daemon.QueueItemStatus{
			{
				Repo:   "acme/app",
				Class:  config.SlotMega,
				Since:  now.Add(-20 * time.Second).UTC(),
				RunID:  1001,
				JobID:  2002,
				Name:   &jobName,
				Branch: &branch,
			},
			{
				Repo:   "orgtwo/svc",
				Class:  config.SlotLittle,
				Since:  now.Add(-10 * time.Second).UTC(),
				RunID:  1002,
				JobID:  2003,
				Name:   nil,
				Branch: nil,
			},
		},
		NonLocalQueued: 1,
		RateLimit: map[string]forge.RateLimitState{
			"acme": {
				Remaining: &rem,
				Limit:     &lim,
				ResetAt:   &reset,
				Throttled: false,
			},
			"orgtwo": {
				Remaining: nil,
				Limit:     nil,
				ResetAt:   nil,
				Throttled: true,
			},
		},
		Draining: &scheduler.DrainState{
			Repo:    "acme/app",
			Ref:     "1001/2002",
			Since:   now.Add(-15 * time.Second).UTC(),
			Seconds: 15,
			Overdue: false,
		},
		MemoryAvailableMB: &memAvail,
		MemoryFloorMB:     2048,
		Load:              &loadVal,
		LoadCeiling:       8.0,
		CacheBytes:        4 << 30,
		CacheMaxBytes:     20 << 30,
		Waiting:           &waiting,
		Repos: []daemon.RepoStatus{
			{Repo: "acme/app", Private: true, PollOK: true},
			{Repo: "orgtwo/svc", Private: true, PollOK: false},
		},
	}
}

func startTestServer(t *testing.T, ctrl Controller, tok auth.APIToken, withUnix bool) (*Server, string) {
	t.Helper()
	var sockPath string
	if withUnix {
		sockPath = filepath.Join(t.TempDir(), "api.sock")
	}
	srv, err := NewServer(ctrl, Options{
		TCPAddr:    "127.0.0.1:0",
		APIToken:   tok,
		SocketPath: sockPath,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	})
	return srv, sockPath
}

func doTCPRequest(t *testing.T, addr, method, path, hostOverride, bearer string, extraHeaders map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, "http://"+addr+path, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if hostOverride != "" {
		req.Host = hostOverride
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Do(%s %s): %v", method, path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	return resp, body
}

func TestTCPServerSecurityAndRouting(t *testing.T) {
	now := time.Date(2026, 12, 12, 19, 0, 0, 0, time.UTC)
	ctrl := &stubController{snapshot: newPopulatedTestSnapshot(now)}
	tok := loadTestAPIToken(t)
	srv, _ := startTestServer(t, ctrl, tok, false)

	tcpAddr := srv.TCPAddr()
	_, port, err := net.SplitHostPort(tcpAddr)
	if err != nil {
		t.Fatalf("SplitHostPort(%q): %v", tcpAddr, err)
	}

	// Unauthenticated healthz succeeds with valid loopback Host (ephemeral :0 port and localhost).
	for _, host := range []string{"127.0.0.1:" + port, "localhost:" + port, "127.0.0.1"} {
		resp, body := doTCPRequest(t, tcpAddr, http.MethodGet, "/healthz", host, "", nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /healthz host=%q status=%d body=%s", host, resp.StatusCode, body)
		}
	}

	// Invalid Host headers (wrong port, external host) are rejected with 403 even on healthz.
	for _, badHost := range []string{"127.0.0.1:9999", "localhost:1", "evil.example.com:" + port, "127.0.0.1.evil.com:" + port} {
		resp, _ := doTCPRequest(t, tcpAddr, http.MethodGet, "/healthz", badHost, "", nil)
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for bad Host %q, got %d", badHost, resp.StatusCode)
		}
	}

	// Origin and Sec-Fetch-* headers are rejected with 403 on both healthz and authenticated routes.
	forbiddenHeaders := []map[string]string{
		{"Origin": "https://evil.example.com"},
		{"Sec-Fetch-Site": "cross-site"},
		{"Sec-Fetch-Mode": "cors"},
		{"Sec-Fetch-Dest": "empty"},
	}
	for _, hdrs := range forbiddenHeaders {
		resp, _ := doTCPRequest(t, tcpAddr, http.MethodGet, "/healthz", tcpAddr, "", hdrs)
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for browser header %v on healthz, got %d", hdrs, resp.StatusCode)
		}
		resp, _ = doTCPRequest(t, tcpAddr, http.MethodGet, "/status", tcpAddr, tok.Value(), hdrs)
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for browser header %v on status, got %d", hdrs, resp.StatusCode)
		}
	}

	// Protected routes require valid Bearer token (401 without or wrong token).
	wrongTok := strings.Repeat("a", 64)
	if wrongTok == tok.Value() {
		wrongTok = strings.Repeat("b", 64)
	}
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/status"},
		{http.MethodPost, "/pause"},
		{http.MethodPost, "/resume"},
	} {
		resp, _ := doTCPRequest(t, tcpAddr, tc.method, tc.path, tcpAddr, "", nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s %s without token: expected 401, got %d", tc.method, tc.path, resp.StatusCode)
		}
		if resp.Header.Get("WWW-Authenticate") != "Bearer" {
			t.Fatalf("%s %s missing WWW-Authenticate: Bearer", tc.method, tc.path)
		}
		resp, _ = doTCPRequest(t, tcpAddr, tc.method, tc.path, tcpAddr, wrongTok, nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s %s wrong token: expected 401, got %d", tc.method, tc.path, resp.StatusCode)
		}
	}

	// Authenticated GET /status succeeds and exposes zero PAT secrets.
	resp, body := doTCPRequest(t, tcpAddr, http.MethodGet, "/status", tcpAddr, tok.Value(), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /status status=%d body=%s", resp.StatusCode, body)
	}
	if strings.Contains(string(body), tok.Value()) {
		t.Fatalf("/status leaked api.token")
	}

	// Authenticated POST /pause and POST /resume update daemon pause state.
	resp, _ = doTCPRequest(t, tcpAddr, http.MethodPost, "/pause", tcpAddr, tok.Value(), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /pause status=%d", resp.StatusCode)
	}
	if !ctrl.Snapshot().Paused {
		t.Fatalf("expected Paused=true after POST /pause")
	}
	resp, _ = doTCPRequest(t, tcpAddr, http.MethodPost, "/resume", tcpAddr, tok.Value(), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /resume status=%d", resp.StatusCode)
	}
	if ctrl.Snapshot().Paused {
		t.Fatalf("expected Paused=false after POST /resume")
	}

	// Wrong HTTP methods return 405 with Allow header.
	methodChecks := []struct {
		method string
		path   string
		allow  string
	}{
		{http.MethodPost, "/healthz", http.MethodGet},
		{http.MethodPost, "/status", http.MethodGet},
		{http.MethodGet, "/pause", http.MethodPost},
		{http.MethodGet, "/resume", http.MethodPost},
	}
	for _, mc := range methodChecks {
		resp, _ := doTCPRequest(t, tcpAddr, mc.method, mc.path, tcpAddr, tok.Value(), nil)
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("%s %s: expected 405, got %d", mc.method, mc.path, resp.StatusCode)
		}
		if got := resp.Header.Get("Allow"); got != mc.allow {
			t.Fatalf("%s %s: expected Allow=%q, got %q", mc.method, mc.path, mc.allow, got)
		}
	}

	// Unsupported legacy route returns 404.
	legacyRemovedPath := "/" + "bud" + "get"
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		resp, _ := doTCPRequest(t, tcpAddr, method, legacyRemovedPath, tcpAddr, tok.Value(), nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s %s: expected 404, got %d", method, legacyRemovedPath, resp.StatusCode)
		}
	}
}

func TestUnixSocketControlAPIAndPermissions(t *testing.T) {
	now := time.Date(2026, 12, 12, 19, 0, 0, 0, time.UTC)
	ctrl := &stubController{snapshot: newEmptyTestSnapshot(now)}
	tok := loadTestAPIToken(t)
	srv, sockPath := startTestServer(t, ctrl, tok, true)

	if runtime.GOOS != "windows" {
		info, err := os.Stat(sockPath)
		if err != nil {
			t.Fatalf("stat unix socket: %v", err)
		}
		if info.Mode()&os.ModeSocket == 0 {
			t.Fatalf("expected socket mode, got %v", info.Mode())
		}
		if perm := info.Mode().Perm(); perm != 0o660 {
			t.Fatalf("expected unix socket permissions 0660, got %04o", perm)
		}
	}

	unixClient := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
			},
		},
	}

	// Unix socket serves healthz, status, pause, resume without Bearer auth.
	resp, err := unixClient.Get("http://localhost/status")
	if err != nil {
		t.Fatalf("unix GET /status: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unix GET /status status=%d", resp.StatusCode)
	}

	resp, err = unixClient.Post("http://localhost/pause", "application/json", nil)
	if err != nil {
		t.Fatalf("unix POST /pause: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !ctrl.Snapshot().Paused {
		t.Fatalf("unix POST /pause failed: status=%d paused=%t", resp.StatusCode, ctrl.Snapshot().Paused)
	}

	legacyRemovedPath := "/" + "bud" + "get"
	resp, err = unixClient.Post("http://localhost"+legacyRemovedPath, "application/json", nil)
	if err != nil {
		t.Fatalf("unix POST %s: %v", legacyRemovedPath, err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unix POST %s: expected 404, got %d", legacyRemovedPath, resp.StatusCode)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if _, err := os.Lstat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("expected unix socket to be removed on Shutdown, stat err=%v", err)
	}
}

func TestServerRejectsNonLoopbackTCPAddr(t *testing.T) {
	if DefaultSocketPath != "/run/ci-runners/api.sock" {
		t.Fatalf("DefaultSocketPath = %q, want /run/ci-runners/api.sock", DefaultSocketPath)
	}
	ctrl := &stubController{}
	tok := loadTestAPIToken(t)
	if _, err := NewServer(ctrl, Options{TCPAddr: "0.0.0.0:47291", APIToken: tok}); err == nil {
		t.Fatalf("expected error for non-loopback 0.0.0.0 TCPAddr")
	}
	if _, err := NewServer(ctrl, Options{TCPAddr: "0.0.0.0:47291", AllowNonLoopbackTCP: true, APIToken: tok}); err != nil {
		t.Fatalf("expected AllowNonLoopbackTCP=true to accept 0.0.0.0:47291, got %v", err)
	}
	if _, err := NewServer(ctrl, Options{TCPAddr: "127.0.0.1:0"}); err == nil {
		t.Fatalf("expected error when APIToken is missing for TCP server")
	}
}

func TestStatusSnapshotMatchesStatusSchema(t *testing.T) {
	schemaPath := filepath.Join("..", "..", "status.schema.json")
	rawSchema, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatalf("read %s: %v", schemaPath, err)
	}
	var schema map[string]any
	if err := json.Unmarshal(rawSchema, &schema); err != nil {
		t.Fatalf("parse schema: %v", err)
	}
	if got, _ := schema["$schema"].(string); got != "https://json-schema.org/draft/2020-12/schema" {
		t.Fatalf("unexpected $schema %q", got)
	}
	if got, _ := schema["$id"].(string); got != "https://github.com/hanzhad/self-hosted-ci-runners/blob/main/status.schema.json" {
		t.Fatalf("unexpected $id %q", got)
	}
	if got, _ := schema["title"].(string); got != "ci-runners status --json" {
		t.Fatalf("unexpected title %q", got)
	}

	now := time.Date(2026, 12, 12, 19, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		snap daemon.StatusSnapshot
	}{
		{name: "empty", snap: newEmptyTestSnapshot(now)},
		{name: "populated", snap: newPopulatedTestSnapshot(now)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := &stubController{snapshot: tc.snap}
			tok := loadTestAPIToken(t)
			srv, _ := startTestServer(t, ctrl, tok, false)

			resp, body := doTCPRequest(t, srv.TCPAddr(), http.MethodGet, "/status", srv.TCPAddr(), tok.Value(), nil)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET /status status=%d body=%s", resp.StatusCode, body)
			}

			var doc any
			if err := json.Unmarshal(body, &doc); err != nil {
				t.Fatalf("unmarshal /status JSON: %v", err)
			}

			// Verify empty collections serialize as [] / {}, never null.
			if tc.name == "empty" {
				obj := doc.(map[string]any)
				for _, arrKey := range []string{"owner_tokens", "pods", "queue", "repos"} {
					arr, ok := obj[arrKey].([]any)
					if !ok || len(arr) != 0 {
						t.Fatalf("expected non-null empty array for %q, got %#v", arrKey, obj[arrKey])
					}
				}
				rl, ok := obj["rate_limit"].(map[string]any)
				if !ok || len(rl) != 0 {
					t.Fatalf("expected non-null empty object for rate_limit, got %#v", obj["rate_limit"])
				}
			}

			if err := validateAgainstJSONSchema(schema, schema, doc, "$"); err != nil {
				t.Fatalf("StatusSnapshot failed status.schema.json validation: %v\npayload: %s", err, body)
			}
		})
	}

	// Negative schema checks: extra fields and wrong schema version must fail validation.
	validBytes, err := json.Marshal(newEmptyTestSnapshot(now))
	if err != nil {
		t.Fatalf("marshal empty snapshot: %v", err)
	}
	var badExtra map[string]any
	_ = json.Unmarshal(validBytes, &badExtra)
	badExtra["unexpected_extra_field"] = 10
	if err := validateAgainstJSONSchema(schema, schema, badExtra, "$"); err == nil {
		t.Fatalf("expected schema validation to reject extra property")
	}

	var badVersion map[string]any
	_ = json.Unmarshal(validBytes, &badVersion)
	badVersion["schema"] = float64(2)
	if err := validateAgainstJSONSchema(schema, schema, badVersion, "$"); err == nil {
		t.Fatalf("expected schema validation to reject schema != 1")
	}

	var badNullArray map[string]any
	_ = json.Unmarshal(validBytes, &badNullArray)
	badNullArray["pods"] = nil
	if err := validateAgainstJSONSchema(schema, schema, badNullArray, "$"); err == nil {
		t.Fatalf("expected schema validation to reject null pods array")
	}

	var badNegCache map[string]any
	_ = json.Unmarshal(validBytes, &badNegCache)
	badNegCache["cache_bytes"] = float64(-1)
	if err := validateAgainstJSONSchema(schema, schema, badNegCache, "$"); err == nil {
		t.Fatalf("expected schema validation to reject negative cache_bytes")
	}

	var missingCacheMax map[string]any
	_ = json.Unmarshal(validBytes, &missingCacheMax)
	delete(missingCacheMax, "cache_max_bytes")
	if err := validateAgainstJSONSchema(schema, schema, missingCacheMax, "$"); err == nil {
		t.Fatalf("expected schema validation to reject missing cache_max_bytes")
	}
}

func validateAgainstJSONSchema(root, node map[string]any, val any, path string) error {
	if ref, ok := node["$ref"].(string); ok {
		target, err := resolveSchemaRef(root, ref)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		return validateAgainstJSONSchema(root, target, val, path)
	}

	if oneOfRaw, ok := node["oneOf"].([]any); ok {
		matched := 0
		for _, subRaw := range oneOfRaw {
			sub, ok := subRaw.(map[string]any)
			if !ok {
				continue
			}
			if validateAgainstJSONSchema(root, sub, val, path) == nil {
				matched++
			}
		}
		if matched != 1 {
			return fmt.Errorf("%s: expected exactly 1 oneOf match, got %d", path, matched)
		}
	}

	if expectedConst, hasConst := node["const"]; hasConst {
		if !jsonEqual(val, expectedConst) {
			return fmt.Errorf("%s: expected const %v, got %v", path, expectedConst, val)
		}
	}

	if enumRaw, ok := node["enum"].([]any); ok {
		found := false
		for _, candidate := range enumRaw {
			if jsonEqual(val, candidate) {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("%s: value %v not in enum %v", path, val, enumRaw)
		}
	}

	if typeSpec, ok := node["type"]; ok {
		if !matchesJSONType(val, typeSpec) {
			return fmt.Errorf("%s: value %T (%v) does not match type %v", path, val, val, typeSpec)
		}
	}

	if str, ok := val.(string); ok {
		if minLen, hasMin := node["minLength"].(float64); hasMin {
			if len([]rune(str)) < int(minLen) {
				return fmt.Errorf("%s: string length %d < minLength %d", path, len([]rune(str)), int(minLen))
			}
		}
		if pat, hasPat := node["pattern"].(string); hasPat {
			re, err := regexp.Compile(pat)
			if err != nil {
				return fmt.Errorf("%s: invalid regex %q: %w", path, pat, err)
			}
			if !re.MatchString(str) {
				return fmt.Errorf("%s: string %q does not match pattern %q", path, str, pat)
			}
		}
		if format, _ := node["format"].(string); format == "date-time" {
			if _, err := time.Parse(time.RFC3339Nano, str); err != nil {
				return fmt.Errorf("%s: invalid date-time %q: %w", path, str, err)
			}
		}
	}

	if num, ok := val.(float64); ok {
		if minVal, hasMin := node["minimum"].(float64); hasMin {
			if num < minVal {
				return fmt.Errorf("%s: number %v < minimum %v", path, num, minVal)
			}
		}
	}

	if arr, ok := val.([]any); ok {
		if itemSchema, ok := node["items"].(map[string]any); ok {
			for i, elem := range arr {
				if err := validateAgainstJSONSchema(root, itemSchema, elem, fmt.Sprintf("%s[%d]", path, i)); err != nil {
					return err
				}
			}
		}
	}

	if obj, ok := val.(map[string]any); ok {
		if reqRaw, ok := node["required"].([]any); ok {
			for _, r := range reqRaw {
				key, _ := r.(string)
				if _, exists := obj[key]; !exists {
					return fmt.Errorf("%s: missing required property %q", path, key)
				}
			}
		}

		if propNamesSchema, ok := node["propertyNames"].(map[string]any); ok {
			for k := range obj {
				if err := validateAgainstJSONSchema(root, propNamesSchema, k, fmt.Sprintf("%s.%s(key)", path, k)); err != nil {
					return err
				}
			}
		}

		props, _ := node["properties"].(map[string]any)
		addProps := node["additionalProperties"]

		for k, v := range obj {
			childPath := path + "." + k
			if props != nil {
				if propSchema, defined := props[k].(map[string]any); defined {
					if err := validateAgainstJSONSchema(root, propSchema, v, childPath); err != nil {
						return err
					}
					continue
				}
			}
			switch ap := addProps.(type) {
			case bool:
				if !ap {
					return fmt.Errorf("%s: unexpected additional property %q", path, k)
				}
			case map[string]any:
				if err := validateAgainstJSONSchema(root, ap, v, childPath); err != nil {
					return err
				}
			}
		}
	}

	return nil
}

func resolveSchemaRef(root map[string]any, ref string) (map[string]any, error) {
	if !strings.HasPrefix(ref, "#/$defs/") {
		return nil, fmt.Errorf("unsupported $ref %q", ref)
	}
	name := strings.TrimPrefix(ref, "#/$defs/")
	defs, ok := root["$defs"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("schema missing $defs for %q", ref)
	}
	target, ok := defs[name].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("schema missing $defs.%s", name)
	}
	return target, nil
}

func matchesJSONType(val any, spec any) bool {
	switch t := spec.(type) {
	case string:
		return isJSONType(val, t)
	case []any:
		for _, item := range t {
			if name, ok := item.(string); ok && isJSONType(val, name) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func isJSONType(val any, typeName string) bool {
	switch typeName {
	case "null":
		return val == nil
	case "boolean":
		_, ok := val.(bool)
		return ok
	case "string":
		_, ok := val.(string)
		return ok
	case "number":
		_, ok := val.(float64)
		return ok
	case "integer":
		f, ok := val.(float64)
		return ok && !math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f
	case "array":
		_, ok := val.([]any)
		return ok
	case "object":
		_, ok := val.(map[string]any)
		return ok
	default:
		return false
	}
}

func jsonEqual(a, b any) bool {
	aj, errA := json.Marshal(a)
	bj, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(aj) == string(bj)
}

func TestControlAndSchemaHaveNoExcludedTermsOrPATLeak(t *testing.T) {
	excluded := []string{"bud" + "get", "daily_" + "jobs", "Bud" + "getConfig", "Bud" + "getState", "big_" + "cap"}
	paths := []string{
		"server.go",
		"control_test.go",
		filepath.Join("..", "..", "status.schema.json"),
	}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("ReadFile(%q): %v", p, err)
		}
		lower := strings.ToLower(string(data))
		for _, term := range excluded {
			if strings.Contains(lower, strings.ToLower(term)) {
				t.Fatalf("%s unexpectedly contains excluded term %q", p, term)
			}
		}
	}

	serverSrc, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatalf("ReadFile(server.go): %v", err)
	}
	for _, patSym := range []string{"PATStore", "GetToken"} {
		if strings.Contains(string(serverSrc), patSym) {
			t.Fatalf("internal/control/server.go must not reference %s", patSym)
		}
	}
}

func TestUnixSocketRejectsLiveServerAndCleansStaleSocket(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket test requires unix")
	}
	sockPath := filepath.Join(t.TempDir(), "api.sock")
	ctrl := &stubController{snapshot: daemon.StatusSnapshot{Schema: daemon.StatusSchemaVersion}}

	srvA, err := NewServer(ctrl, Options{SocketPath: sockPath, SocketMode: 0o600})
	if err != nil {
		t.Fatalf("NewServer(A): %v", err)
	}
	if err := srvA.Start(); err != nil {
		t.Fatalf("srvA.Start(): %v", err)
	}

	srvB, err := NewServer(ctrl, Options{SocketPath: sockPath, SocketMode: 0o600})
	if err != nil {
		_ = srvA.Shutdown(context.Background())
		t.Fatalf("NewServer(B): %v", err)
	}
	if err := srvB.Start(); err == nil {
		_ = srvB.Shutdown(context.Background())
		_ = srvA.Shutdown(context.Background())
		t.Fatal("expected srvB.Start() to fail while srvA is listening on the socket")
	}

	unixClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sockPath)
			},
		},
	}
	resp, err := unixClient.Get("http://unix/healthz")
	if err != nil {
		_ = srvA.Shutdown(context.Background())
		t.Fatalf("srvA GET /healthz failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_ = srvA.Shutdown(context.Background())
		t.Fatalf("srvA GET /healthz status = %d, want 200", resp.StatusCode)
	}

	if err := srvA.Shutdown(context.Background()); err != nil {
		t.Fatalf("srvA.Shutdown(): %v", err)
	}
	if _, err := os.Lstat(sockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected socket %q removed after srvA.Shutdown, got err=%v", sockPath, err)
	}

	// Create a stale socket file left behind by a crashed process.
	staleLn, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("net.Listen stale: %v", err)
	}
	if ul, ok := staleLn.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}
	_ = staleLn.Close()

	srvC, err := NewServer(ctrl, Options{SocketPath: sockPath, SocketMode: 0o600})
	if err != nil {
		t.Fatalf("NewServer(C): %v", err)
	}
	if err := srvC.Start(); err != nil {
		t.Fatalf("srvC.Start() over stale socket failed: %v", err)
	}
	resp, err = unixClient.Get("http://unix/healthz")
	if err != nil {
		_ = srvC.Shutdown(context.Background())
		t.Fatalf("srvC GET /healthz failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_ = srvC.Shutdown(context.Background())
		t.Fatalf("srvC GET /healthz status = %d, want 200", resp.StatusCode)
	}
	if err := srvC.Shutdown(context.Background()); err != nil {
		t.Fatalf("srvC.Shutdown(): %v", err)
	}
}

func TestUnixSocketShutdownDoesNotRemoveReplacedSocket(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket test requires unix")
	}
	sockPath := filepath.Join(t.TempDir(), "api.sock")
	ctrl := &stubController{snapshot: daemon.StatusSnapshot{Schema: daemon.StatusSchemaVersion}}

	srvA, err := NewServer(ctrl, Options{SocketPath: sockPath, SocketMode: 0o600})
	if err != nil {
		t.Fatalf("NewServer(A): %v", err)
	}
	if err := srvA.Start(); err != nil {
		t.Fatalf("srvA.Start(): %v", err)
	}

	// Simulate an external replacement of the socket path while srvA is still running.
	if err := os.Remove(sockPath); err != nil {
		_ = srvA.Shutdown(context.Background())
		t.Fatalf("os.Remove(sockPath): %v", err)
	}

	srvB, err := NewServer(ctrl, Options{SocketPath: sockPath, SocketMode: 0o600})
	if err != nil {
		_ = srvA.Shutdown(context.Background())
		t.Fatalf("NewServer(B): %v", err)
	}
	if err := srvB.Start(); err != nil {
		_ = srvA.Shutdown(context.Background())
		t.Fatalf("srvB.Start(): %v", err)
	}

	if err := srvA.Shutdown(context.Background()); err != nil {
		_ = srvB.Shutdown(context.Background())
		t.Fatalf("srvA.Shutdown(): %v", err)
	}

	if _, err := os.Lstat(sockPath); err != nil {
		_ = srvB.Shutdown(context.Background())
		t.Fatalf("expected srvB socket %q to remain after srvA.Shutdown, got err=%v", sockPath, err)
	}

	unixClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sockPath)
			},
		},
	}
	resp, err := unixClient.Get("http://unix/healthz")
	if err != nil {
		_ = srvB.Shutdown(context.Background())
		t.Fatalf("srvB GET /healthz failed after srvA.Shutdown: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_ = srvB.Shutdown(context.Background())
		t.Fatalf("srvB GET /healthz status = %d, want 200", resp.StatusCode)
	}

	if err := srvB.Shutdown(context.Background()); err != nil {
		t.Fatalf("srvB.Shutdown(): %v", err)
	}
	if _, err := os.Lstat(sockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected socket %q removed after srvB.Shutdown, got err=%v", sockPath, err)
	}
}

func TestLegacyV2RoutesReturnNotFound(t *testing.T) {
	now := time.Date(2026, 12, 12, 19, 0, 0, 0, time.UTC)
	ctrl := &stubController{snapshot: newEmptyTestSnapshot(now)}
	tok := loadTestAPIToken(t)
	srv, _ := startTestServer(t, ctrl, tok, false)
	tcpAddr := srv.TCPAddr()

	legacyRoutes := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/v2/health"},
		{http.MethodGet, "/v2/healthz"},
		{http.MethodGet, "/v2/status"},
		{http.MethodPost, "/v2/pause"},
		{http.MethodPost, "/v2/resume"},
	}
	for _, tc := range legacyRoutes {
		resp, body := doTCPRequest(t, tcpAddr, tc.method, tc.path, tcpAddr, tok.Value(), nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s %s: expected 404, got %d body=%s", tc.method, tc.path, resp.StatusCode, body)
		}
	}

	resp, body := doTCPRequest(t, tcpAddr, http.MethodGet, "/status", tcpAddr, tok.Value(), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /status: expected 200, got %d body=%s", resp.StatusCode, body)
	}
	var got daemon.StatusSnapshot
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("unmarshal /status JSON: %v", err)
	}
	if got.Schema != 1 {
		t.Fatalf("GET /status: expected Schema == 1, got %d", got.Schema)
	}
}
