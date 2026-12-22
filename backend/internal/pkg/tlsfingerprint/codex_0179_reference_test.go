//go:build linux

package tlsfingerprint

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Exercise certificate verification and HTTP exchange with the unchanged
// gateway transport. The official CLI loopback evidence is a separate run.
func TestCodex0179TLSInterop(t *testing.T) {
	// Linux reads SSL_CERT_FILE once per process. Isolate the temporary trust
	// root so this test is independent of other tests and their execution order.
	const child = "SUB2API_TEST_CODEX_TLS_LOOPBACK"
	if os.Getenv(child) != "1" {
		t.Run("NativeHTTPFallbackOffer", checkNativeHTTPFallbackOffer)
		executable, err := os.Executable()
		require.NoError(t, err)
		cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestCodex0179TLSInterop$")
		cmd.Env = append(os.Environ(), child+"=1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return
	}

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || r.TLS.Version != tls.VersionTLS13 || r.Proto != "HTTP/1.1" || r.URL.Path != "/backend-api/codex/responses" {
			http.Error(w, "unexpected TLS or HTTP negotiation", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\"}\n\n")
	}))
	defer server.Close()
	roots := filepath.Join(t.TempDir(), "localhost.pem")
	require.NoError(t, os.WriteFile(roots, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600))
	t.Setenv("SSL_CERT_FILE", roots)
	profile := OpenAICodexLinuxProfile()
	transport := &http.Transport{DialTLSContext: NewDialer(profile, nil).DialTLSContext, DisableCompression: profile.DisableCompression}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	resp, err := client.Post(server.URL+"/backend-api/codex/responses", "application/json", strings.NewReader("{}"))
	require.NoError(t, err)
	defer func() { require.NoError(t, resp.Body.Close()) }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, "data: {\"type\":\"response.completed\"}\n\n", string(body))
}

// Compare the two CLI observations only. The fallback span failed during
// routing discovery, before any Responses POST could be observed.
func checkNativeHTTPFallbackOffer(t *testing.T) {
	read := func(path string) []byte {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.True(t, gjson.ValidBytes(data))
		return data
	}
	provenance := gjson.ParseBytes(read("../../service/testdata/codex_exec_0179_linux_amd64/provenance.json"))
	require.Equal(t, "rust-v0.179.0", provenance.Get("release_tag").String())
	require.Equal(t, "edfc602904a8b44824d8741ee1c38574ba880734157e17181de72aa56deac316", provenance.Get("binaries.codex.extracted_binary_sha256").String())
	capture := provenance.Get("layers.native_http_fallback_offer")
	for _, key := range []string{"temporary_container_trust_root", "ca_environment_override", "proxy"} {
		require.Equal(t, "false", capture.Get(key).Raw, key)
	}
	require.Equal(t, "responses_http", capture.Get("span").String())
	require.Equal(t, "workspace_routing_discovery", capture.Get("stage").String())
	require.Positive(t, capture.Get("identical_offers").Int())
	require.Positive(t, capture.Get("unknown_ca_alerts_whole_run").Int())
	require.Equal(t, "0", capture.Get("responses_posts").Raw)
	require.Equal(t, "1", capture.Get("exit_code").Raw)
	raw := read("testdata/codex_exec_0179_linux_amd64_clienthello.json")
	require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(raw)), capture.Get("fixture_sha256").String())
	offer := gjson.ParseBytes(raw)
	old := gjson.ParseBytes(read("testdata/codex_exec_0177_linux_amd64_clienthello.json"))
	for _, key := range []string{"sni", "legacy_version", "tls_record_version", "session_id_bytes", "cipher_suites", "compression_methods", "extensions.10", "extensions.11", "extensions.13", "extensions.43", "extensions.45"} {
		require.JSONEq(t, old.Get(key).Raw, offer.Get(key).Raw, key)
	}
	require.JSONEq(t, old.Get("extension_lengths.#.type").Raw, offer.Get("extension_order").Raw)
	require.JSONEq(t, old.Get("key_share_lengths.#.group").Raw, offer.Get("extensions.51").Raw)
}
