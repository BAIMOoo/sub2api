package codexprobe

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type memoryConn struct{ bytes.Buffer }

func (c *memoryConn) Close() error                     { return nil }
func (c *memoryConn) LocalAddr() net.Addr              { return nil }
func (c *memoryConn) RemoteAddr() net.Addr             { return nil }
func (c *memoryConn) SetDeadline(time.Time) error      { return nil }
func (c *memoryConn) SetReadDeadline(time.Time) error  { return nil }
func (c *memoryConn) SetWriteDeadline(time.Time) error { return nil }

func testProbe(t *testing.T, limit int) (context.Context, Config) {
	t.Helper()
	digest := sha256.Sum256([]byte("socks5h://user:password@proxy:1080"))
	cfg := Config{Secret: strings.Repeat("s", 40), APIKeyID: 31, AccountID: 41,
		ProxyID: 51, ProxySHA256: hex.EncodeToString(digest[:]), OutputDir: t.TempDir(), MaxRequests: limit}
	ticket := Ticket{Run: fmt.Sprintf("run-%d", time.Now().UnixNano()), Sample: "native-standard", Expires: time.Now().Add(time.Hour).Unix()}
	raw, _ := json.Marshal(ticket)
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, []byte(cfg.Secret))
	_, _ = mac.Write([]byte(encoded))
	req := httptest.NewRequest("POST", "https://gateway/v1/responses", nil)
	req.Header.Set(Header, encoded+"."+hex.EncodeToString(mac.Sum(nil)))
	auth, err := authenticate(req, 31, cfg, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if auth.Header.Get(Header) != "" {
		t.Fatal("probe authentication leaked upstream")
	}
	if _, err := authenticate(req, 32, cfg, time.Now()); err == nil {
		t.Fatal("different API key accepted")
	}
	if _, err := authenticate(req, 31, cfg, time.Now().Add(2*time.Hour)); err == nil {
		t.Fatal("expired ticket accepted")
	}
	req.Header.Set(Header, req.Header.Get(Header)+"0")
	if _, err := authenticate(req, 31, cfg, time.Now()); err == nil {
		t.Fatal("forged signature accepted")
	}
	return auth.Context(), cfg
}

func TestProbeFragmentedWireRedactionAndRestartBudget(t *testing.T) {
	ctx, cfg := testProbe(t, 1)
	turnMeta := `{"installation_id":"47143ab4-9c0e-46e5-861e-78e5d405d398","session_id":"session","sandbox":"seccomp"}`
	body := `{"input":"private prompt","prompt_cache_key":"session","client_metadata":{"originator":"codex_exec","session_id":"session","thread_id":"thread","x-codex-window-id":"window","x-codex-installation-id":"47143ab4-9c0e-46e5-861e-78e5d405d398","x-codex-turn-metadata":"{\"installation_id\":\"47143ab4-9c0e-46e5-861e-78e5d405d398\",\"session_id\":\"session\",\"sandbox\":\"seccomp\"}"},"unknown_field":"must remain visible"}`
	head := fmt.Sprintf("POST /backend-api/codex/responses HTTP/1.1\r\nversion: 0.179.0\r\noriginator: codex_exec\r\nx-codex-exclude-stream-fields: delta.sequence_number,reasoning.added.encrypted_content\r\nx-codex-exclude: tools,usage.attribution\r\nauthorization: Bearer NEVER_SAVE_ME\r\ncookie: secret-cookie\r\nx-codex-turn-metadata: %s\r\nx-codex-installation-id: 47143ab4-9c0e-46e5-861e-78e5d405d398\r\nsession-id: session\r\nthread-id: thread\r\nx-codex-window-id: window\r\nhost: chatgpt.com\r\ncontent-type: application/json\r\ncontent-length: %d\r\n\r\n", turnMeta, len(body))
	dst := &memoryConn{}
	conn := WrapHTTP(ctx, dst)
	wire := head + body
	for start := 0; start < len(wire); start += 7 {
		end := start + 7
		if end > len(wire) {
			end = len(wire)
		}
		if n, err := conn.Write([]byte(wire[start:end])); err != nil || n != end-start {
			t.Fatalf("fragment: %d %v", n, err)
		}
	}
	_ = conn.Close()
	if dst.String() != wire {
		t.Fatal("observer changed the wire")
	}
	files, _ := filepath.Glob(filepath.Join(cfg.OutputDir, "*", "*-http-*.json"))
	if len(files) != 1 {
		t.Fatalf("evidence files: %v", files)
	}
	raw, _ := os.ReadFile(files[0])
	for _, secret := range []string{"NEVER_SAVE_ME", "secret-cookie", "private prompt", "must remain visible", "seccomp"} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("persisted %s", secret)
		}
	}
	if !bytes.Contains(raw, []byte("unknown_field")) {
		t.Fatal("silently dropped unknown field")
	}
	if !bytes.Contains(raw, []byte(`"metadata_originator_matches":true`)) {
		t.Fatal("missing body and header originator parity check")
	}
	if !bytes.Contains(raw, []byte(`"x-codex-exclude":"tools,usage.attribution"`)) ||
		!bytes.Contains(raw, []byte(`"x-codex-exclude-stream-fields":"delta.sequence_number,reasoning.added.encrypted_content"`)) {
		t.Fatal("expected fixed exclude headers to stay unredacted")
	}
	if bytes.Contains(raw, []byte("47143ab4-9c0e-46e5-861e-78e5d405d398")) {
		t.Fatal("persisted raw x-codex-installation-id")
	}
	if !bytes.Contains(raw, []byte(`"x-codex-installation-id":"uuid"`)) ||
		!bytes.Contains(raw, []byte(`"metadata_installation_matches":true`)) ||
		!bytes.Contains(raw, []byte(`"header_turn_metadata_installation_matches":true`)) ||
		!bytes.Contains(raw, []byte(`"body_turn_metadata_installation_matches":true`)) ||
		!bytes.Contains(raw, []byte(`"turn_metadata_installation_matches":true`)) {
		t.Fatal("missing x-codex-installation-id format or three-way parity checks")
	}
	// Simulate process-local counters being lost on restart.
	p := FromContext(ctx)
	p.run.count = 0
	other := &memoryConn{}
	if _, err := WrapHTTP(ctx, other).Write([]byte(wire)); err == nil {
		t.Fatal("restart bypassed budget")
	}
	if other.Len() != 0 {
		t.Fatal("over-budget bytes reached upstream")
	}
}

func TestProbeInstallationIDThreeWayParityAndFormat(t *testing.T) {
	const (
		installA = "47143ab4-9c0e-46e5-861e-78e5d405d398"
		installB = "99999999-9999-4999-8999-999999999999"
		hex32ID  = "47143ab49c0e46e5861e78e5d405d398"
	)

	cases := []struct {
		name            string
		headerInstall   string
		metaInstall     string
		headerTurnJSON  string
		bodyTurnJSON    string
		omitBodyTurn    bool
		wantFormat      string
		wantMetaMatch   bool
		wantHeaderMatch bool
		wantBodyPresent bool
		wantBodyMatch   bool
		wantTurnMatch   bool
		mustNotContain  []string
	}{
		{
			name:            "turn_metadata_mismatch_both",
			headerInstall:   installA,
			metaInstall:     installA,
			headerTurnJSON:  fmt.Sprintf(`{"installation_id":%q}`, installB),
			bodyTurnJSON:    fmt.Sprintf(`{"installation_id":%q}`, installB),
			wantFormat:      "uuid",
			wantMetaMatch:   true,
			wantHeaderMatch: false,
			wantBodyPresent: true,
			wantBodyMatch:   false,
			wantTurnMatch:   false,
			mustNotContain:  []string{installA, installB},
		},
		{
			name:            "turn_metadata_mismatch_body_only",
			headerInstall:   installA,
			metaInstall:     installA,
			headerTurnJSON:  fmt.Sprintf(`{"installation_id":%q}`, installA),
			bodyTurnJSON:    fmt.Sprintf(`{"installation_id":%q}`, installB),
			wantFormat:      "uuid",
			wantMetaMatch:   true,
			wantHeaderMatch: true,
			wantBodyPresent: true,
			wantBodyMatch:   false,
			wantTurnMatch:   false,
			mustNotContain:  []string{installA, installB},
		},
		{
			name:            "turn_metadata_mismatch_header_only",
			headerInstall:   installA,
			metaInstall:     installA,
			headerTurnJSON:  fmt.Sprintf(`{"installation_id":%q}`, installB),
			bodyTurnJSON:    fmt.Sprintf(`{"installation_id":%q}`, installA),
			wantFormat:      "uuid",
			wantMetaMatch:   true,
			wantHeaderMatch: false,
			wantBodyPresent: true,
			wantBodyMatch:   true,
			wantTurnMatch:   false,
			mustNotContain:  []string{installA, installB},
		},
		{
			name:            "body_turn_metadata_omitted_keeps_body_check_absent",
			headerInstall:   installA,
			metaInstall:     installA,
			headerTurnJSON:  fmt.Sprintf(`{"installation_id":%q}`, installA),
			omitBodyTurn:    true,
			wantFormat:      "uuid",
			wantMetaMatch:   true,
			wantHeaderMatch: true,
			wantBodyPresent: false,
			wantTurnMatch:   true,
			mustNotContain:  []string{installA},
		},
		{
			name:            "hex32_reported_distinct_from_uuid",
			headerInstall:   hex32ID,
			metaInstall:     hex32ID,
			headerTurnJSON:  fmt.Sprintf(`{"installation_id":%q}`, hex32ID),
			bodyTurnJSON:    fmt.Sprintf(`{"installation_id":%q}`, hex32ID),
			wantFormat:      "hex32",
			wantMetaMatch:   true,
			wantHeaderMatch: true,
			wantBodyPresent: true,
			wantBodyMatch:   true,
			wantTurnMatch:   true,
			mustNotContain:  []string{hex32ID},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cfg := testProbe(t, 1)
			clientMeta := map[string]any{
				"session_id":              "01a26914-ee30-72f3-aa12-916b15010a11",
				"x-codex-installation-id": tc.metaInstall,
			}
			if !tc.omitBodyTurn {
				clientMeta["x-codex-turn-metadata"] = tc.bodyTurnJSON
			}
			payload, err := json.Marshal(map[string]any{
				"prompt_cache_key": "01a26914-ee30-72f3-aa12-916b15010a11",
				"client_metadata":  clientMeta,
			})
			if err != nil {
				t.Fatal(err)
			}
			head := fmt.Sprintf("POST /backend-api/codex/responses HTTP/1.1\r\nversion: 0.177.3\r\nx-codex-turn-metadata: %s\r\nx-codex-installation-id: %s\r\nsession-id: 01a26914-ee30-72f3-aa12-916b15010a11\r\nhost: chatgpt.com\r\ncontent-type: application/json\r\ncontent-length: %d\r\n\r\n", tc.headerTurnJSON, tc.headerInstall, len(payload))
			dst := &memoryConn{}
			conn := WrapHTTP(ctx, dst)
			if _, err := conn.Write(append([]byte(head), payload...)); err != nil {
				t.Fatal(err)
			}
			_ = conn.Close()

			files, _ := filepath.Glob(filepath.Join(cfg.OutputDir, "*", "*-http-*.json"))
			if len(files) != 1 {
				t.Fatalf("evidence files: %v", files)
			}
			raw, _ := os.ReadFile(files[0])
			for _, secret := range tc.mustNotContain {
				if bytes.Contains(raw, []byte(secret)) {
					t.Fatalf("persisted raw installation id %s", secret)
				}
			}
			var record struct {
				Data struct {
					IdentityChecks  map[string]bool   `json:"identity_checks"`
					IdentityFormats map[string]string `json:"identity_formats"`
				} `json:"data"`
			}
			if err := json.Unmarshal(raw, &record); err != nil {
				t.Fatal(err)
			}
			if got := record.Data.IdentityFormats["x-codex-installation-id"]; got != tc.wantFormat {
				t.Fatalf("format = %q, want %q", got, tc.wantFormat)
			}
			if got := record.Data.IdentityChecks["metadata_installation_matches"]; got != tc.wantMetaMatch {
				t.Fatalf("metadata_installation_matches = %v, want %v", got, tc.wantMetaMatch)
			}
			if got, ok := record.Data.IdentityChecks["header_turn_metadata_installation_matches"]; !ok || got != tc.wantHeaderMatch {
				t.Fatalf("header_turn_metadata_installation_matches = (%v, %v), want (%v, true)", got, ok, tc.wantHeaderMatch)
			}
			gotBody, bodyPresent := record.Data.IdentityChecks["body_turn_metadata_installation_matches"]
			if bodyPresent != tc.wantBodyPresent || (bodyPresent && gotBody != tc.wantBodyMatch) {
				t.Fatalf("body_turn_metadata_installation_matches = (%v, %v), want (%v, %v)", gotBody, bodyPresent, tc.wantBodyMatch, tc.wantBodyPresent)
			}
			if got := record.Data.IdentityChecks["turn_metadata_installation_matches"]; got != tc.wantTurnMatch {
				t.Fatalf("turn_metadata_installation_matches = %v, want %v", got, tc.wantTurnMatch)
			}
		})
	}
}

func TestProbeSelectionProxyAndIncompleteEvidence(t *testing.T) {
	ctx, cfg := testProbe(t, 3)
	if CheckSelection(ctx, 42, 51, true) == nil {
		t.Fatal("wrong account accepted")
	}
	if CheckSelection(ctx, 41, 52, true) == nil {
		t.Fatal("proxy fallback accepted")
	}
	req := httptest.NewRequest("POST", "https://chatgpt.com/backend-api/codex/responses", nil)
	p := FromContext(ctx)
	if p.CheckTransport(req, 41, "") == nil {
		t.Fatal("direct fallback accepted")
	}
	if p.CheckTransport(req, 41, "socks5h://user:password@proxy:1080") != nil {
		t.Fatal("expected proxy refused")
	}
	dst := &memoryConn{}
	conn := WrapHTTP(ctx, dst)
	_, err := conn.Write([]byte("POST /backend-api/codex/responses HTTP/1.1\r\nhost: chatgpt.com\r\ncontent-length: 100\r\n\r\n{}"))
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	files, _ := filepath.Glob(filepath.Join(cfg.OutputDir, "*", "*-incomplete-*.json"))
	if len(files) != 1 {
		t.Fatal("partial capture did not produce incomplete evidence")
	}
}

func TestProbeRejectsUnboundedBodiesBeforeSending(t *testing.T) {
	for _, header := range []string{"transfer-encoding: chunked", "content-length: 99999999", "expect: 100-continue\r\ncontent-length: 1"} {
		ctx, _ := testProbe(t, 3)
		dst := &memoryConn{}
		_, err := WrapHTTP(ctx, dst).Write([]byte("POST /backend-api/codex/responses HTTP/1.1\r\nhost: chatgpt.com\r\n" + header + "\r\n\r\n"))
		if err == nil || dst.Len() != 0 {
			t.Fatalf("unbounded request sent: %s", header)
		}
	}
}

func TestProbeClientHelloFragmentation(t *testing.T) {
	ctx, cfg := testProbe(t, 3)
	// Minimal ClientHello with supported_versions, no random material retained.
	body := []byte{3, 3}
	body = append(body, bytes.Repeat([]byte{0x77}, 32)...)
	body = append(body, 0, 0, 2, 0x13, 1, 1, 0, 0, 7, 0, 43, 0, 3, 2, 3, 4)
	hello := append([]byte{1, 0, 0, byte(len(body))}, body...)
	record := append([]byte{22, 3, 1, 0, byte(len(hello))}, hello...)
	dst := &memoryConn{}
	conn := WrapTLS(ctx, dst)
	for _, b := range record {
		if _, err := conn.Write([]byte{b}); err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(dst.Bytes(), record) {
		t.Fatal("TLS observer changed bytes")
	}
	files, _ := filepath.Glob(filepath.Join(cfg.OutputDir, "*", "*-tls-*.json"))
	if len(files) != 1 {
		t.Fatal("missing TLS evidence")
	}
	raw, _ := os.ReadFile(files[0])
	if bytes.Contains(raw, []byte(strings.Repeat("w", 32))) {
		t.Fatal("TLS random persisted")
	}
	if !bytes.Contains(raw, []byte("772")) {
		t.Fatal("TLS supported version missing")
	}
}

func TestProbeExplicitDirectEgressMode(t *testing.T) {
	signReq := func(cfg Config) *http.Request {
		ticket := Ticket{Run: fmt.Sprintf("run-direct-%d", time.Now().UnixNano()), Sample: "native-direct", Expires: time.Now().Add(time.Hour).Unix()}
		raw, _ := json.Marshal(ticket)
		encoded := base64.RawURLEncoding.EncodeToString(raw)
		mac := hmac.New(sha256.New, []byte(cfg.Secret))
		_, _ = mac.Write([]byte(encoded))
		req := httptest.NewRequest("POST", "https://gateway/v1/responses", nil)
		req.Header.Set(Header, encoded+"."+hex.EncodeToString(mac.Sum(nil)))
		return req
	}

	baseCfg := Config{
		Secret:       strings.Repeat("s", 40),
		APIKeyID:     31,
		AccountID:    41,
		DirectEgress: true,
		OutputDir:    t.TempDir(),
		MaxRequests:  3,
	}
	auth, err := authenticate(signReq(baseCfg), 31, baseCfg, time.Now())
	if err != nil {
		t.Fatalf("explicit direct egress rejected: %v", err)
	}
	ctx := auth.Context()
	if err := CheckSelection(ctx, 41, 0, true); err != nil {
		t.Fatalf("direct account rejected: %v", err)
	}
	if err := CheckSelection(ctx, 41, 1, true); err == nil {
		t.Fatal("proxied account accepted under direct_egress mode")
	}
	upstreamReq := httptest.NewRequest("POST", "https://chatgpt.com/backend-api/codex/responses", nil)
	p := FromContext(ctx)
	if err := p.CheckTransport(upstreamReq, 41, ""); err != nil {
		t.Fatalf("direct transport rejected: %v", err)
	}
	if err := p.CheckTransport(upstreamReq, 41, "socks5h://proxy:1080"); err == nil {
		t.Fatal("proxied transport accepted under direct_egress mode")
	}

	// Conflicting or implicit configs must fail closed.
	for _, bad := range []Config{
		{Secret: baseCfg.Secret, APIKeyID: 31, AccountID: 41, DirectEgress: true, ProxyID: 1, OutputDir: baseCfg.OutputDir, MaxRequests: 3},
		{Secret: baseCfg.Secret, APIKeyID: 31, AccountID: 41, DirectEgress: true, ProxySHA256: strings.Repeat("a", 64), OutputDir: baseCfg.OutputDir, MaxRequests: 3},
		{Secret: baseCfg.Secret, APIKeyID: 31, AccountID: 41, DirectEgress: false, OutputDir: baseCfg.OutputDir, MaxRequests: 3},
	} {
		if _, err := authenticate(signReq(bad), 31, bad, time.Now()); err == nil {
			t.Fatalf("invalid egress config accepted: %+v", bad)
		}
	}
}

func TestProbeAccountIDsAllowlist(t *testing.T) {
	signReq := func(cfg Config) *http.Request {
		ticket := Ticket{Run: fmt.Sprintf("run-acct-%d", time.Now().UnixNano()), Sample: "native-multi", Expires: time.Now().Add(time.Hour).Unix()}
		raw, _ := json.Marshal(ticket)
		encoded := base64.RawURLEncoding.EncodeToString(raw)
		mac := hmac.New(sha256.New, []byte(cfg.Secret))
		_, _ = mac.Write([]byte(encoded))
		req := httptest.NewRequest("POST", "https://gateway/v1/responses", nil)
		req.Header.Set(Header, encoded+"."+hex.EncodeToString(mac.Sum(nil)))
		return req
	}

	dir := t.TempDir()
	secret := strings.Repeat("s", 40)
	for _, cfg := range []Config{
		{Secret: secret, APIKeyID: 22, AccountIDs: []int64{8, 9}, DirectEgress: true, OutputDir: dir, MaxRequests: 3},
		{Secret: secret, APIKeyID: 22, AccountID: 9, AccountIDs: []int64{8, 9}, DirectEgress: true, OutputDir: dir, MaxRequests: 3},
	} {
		auth, err := authenticate(signReq(cfg), 22, cfg, time.Now())
		if err != nil {
			t.Fatalf("allowlist config rejected: %v", err)
		}
		ctx := auth.Context()
		p := FromContext(ctx)
		upstreamReq := httptest.NewRequest("POST", "https://chatgpt.com/backend-api/codex/responses", nil)
		for _, allowed := range []int64{8, 9} {
			if err := CheckSelection(ctx, allowed, 0, true); err != nil {
				t.Fatalf("allowed account %d rejected in selection: %v", allowed, err)
			}
			if err := p.CheckTransport(upstreamReq, allowed, ""); err != nil {
				t.Fatalf("allowed account %d rejected in transport: %v", allowed, err)
			}
		}
		if err := CheckSelection(ctx, 8, 0, true); err != nil {
			t.Fatalf("re-select account 8: %v", err)
		}
		if err := p.Emit("tls", map[string]any{"ok": true}); err != nil {
			t.Fatalf("emit evidence: %v", err)
		}
		files, _ := filepath.Glob(filepath.Join(dir, p.ticket.Run, "*-tls-*.json"))
		if len(files) != 1 {
			t.Fatalf("expected 1 tls evidence file, got %v", files)
		}
		raw, _ := os.ReadFile(files[0])
		var emitted struct {
			AccountID int64 `json:"account_id"`
		}
		if err := json.Unmarshal(raw, &emitted); err != nil || emitted.AccountID != 8 {
			t.Fatalf("emitted account_id = %d (err=%v), want 8", emitted.AccountID, err)
		}
		for _, denied := range []int64{0, 7, 10} {
			if CheckSelection(ctx, denied, 0, true) == nil {
				t.Fatalf("disallowed account %d accepted in selection", denied)
			}
			if p.CheckTransport(upstreamReq, denied, "") == nil {
				t.Fatalf("disallowed account %d accepted in transport", denied)
			}
		}
	}

	tooMany := make([]int64, maxAllowedAccounts+1)
	for i := range tooMany {
		tooMany[i] = int64(i + 1)
	}
	for _, bad := range []Config{
		{Secret: secret, APIKeyID: 22, DirectEgress: true, OutputDir: dir, MaxRequests: 3},
		{Secret: secret, APIKeyID: 22, AccountID: -1, DirectEgress: true, OutputDir: dir, MaxRequests: 3},
		{Secret: secret, APIKeyID: 22, AccountIDs: []int64{8, 0}, DirectEgress: true, OutputDir: dir, MaxRequests: 3},
		{Secret: secret, APIKeyID: 22, AccountIDs: []int64{8, -9}, DirectEgress: true, OutputDir: dir, MaxRequests: 3},
		{Secret: secret, APIKeyID: 22, AccountID: 7, AccountIDs: []int64{8, 9}, DirectEgress: true, OutputDir: dir, MaxRequests: 3},
		{Secret: secret, APIKeyID: 22, AccountIDs: tooMany, DirectEgress: true, OutputDir: dir, MaxRequests: 3},
	} {
		if _, err := authenticate(signReq(bad), 22, bad, time.Now()); err == nil {
			t.Fatalf("invalid account allowlist accepted: %+v", bad)
		}
	}
}

func TestProbeUserAgentContractCapture(t *testing.T) {
	alpine := "codex_exec/0.177.3 (Alpine Linux 3.24.4; x86_64) unknown (codex_exec; 0.177.3)"
	ubuntu := "codex_exec/0.177.3 (Ubuntu 24.4.0; x86_64) unknown (codex_exec; 0.177.3)"
	want := "codex_exec/0.177.3 (<linux-os>; x86_64) unknown (codex_exec; 0.177.3)"
	if got := userAgentContract(alpine); got != want {
		t.Fatalf("alpine contract = %q, want %q", got, want)
	}
	if got := userAgentContract(ubuntu); got != want {
		t.Fatalf("ubuntu contract = %q, want %q", got, want)
	}
	if got := userAgentContract("codex_exec/0.178.0 (Ubuntu 24.4.0; x86_64) unknown (codex_exec; 0.178.0)"); got == want {
		t.Fatal("different codex version collapsed into same contract")
	}
	for _, nonLinuxOrUnexpected := range []string{
		"codex_exec/0.177.3 (macOS 15.1; x86_64) unknown (codex_exec; 0.177.3)",
		"codex_exec/0.177.3 (Windows 11; x86_64) unknown (codex_exec; 0.177.3)",
		"curl/8.7.1",
		"",
	} {
		if got := userAgentContract(nonLinuxOrUnexpected); got != "" {
			t.Fatalf("unexpected contract %q for %q", got, nonLinuxOrUnexpected)
		}
	}

	ctx, cfg := testProbe(t, 1)
	body := `{"input":[],"prompt_cache_key":"session"}`
	head := fmt.Sprintf("POST /backend-api/codex/responses HTTP/1.1\r\nhost: chatgpt.com\r\nuser-agent: %s\r\ncontent-type: application/json\r\ncontent-length: %d\r\n\r\n", alpine, len(body))
	dst := &memoryConn{}
	conn := WrapHTTP(ctx, dst)
	if _, err := conn.Write([]byte(head + body)); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	files, _ := filepath.Glob(filepath.Join(cfg.OutputDir, "*", "*-http-*.json"))
	if len(files) != 1 {
		t.Fatalf("evidence files: %v", files)
	}
	raw, _ := os.ReadFile(files[0])
	if bytes.Contains(raw, []byte("Alpine Linux 3.24.4")) {
		t.Fatal("raw Linux distro leaked into captured evidence")
	}
	var parsed struct {
		AccountID int64 `json:"account_id"`
		Data      struct {
			UserAgentContract string `json:"user_agent_contract"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal evidence: %v", err)
	}
	if parsed.Data.UserAgentContract != want {
		t.Fatalf("user_agent_contract = %q, want %q", parsed.Data.UserAgentContract, want)
	}
}
