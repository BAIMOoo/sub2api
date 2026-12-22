//go:build linux

package tlsfingerprint

import (
	"crypto/tls"
	"encoding/pem"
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
)

// Exercise certificate verification and HTTP exchange with the unchanged
// gateway transport. The official CLI loopback evidence is a separate run.
func TestCodex0179TLSInterop(t *testing.T) {
	// Linux reads SSL_CERT_FILE once per process. Isolate the temporary trust
	// root so this test is independent of other tests and their execution order.
	const child = "SUB2API_TEST_CODEX_TLS_LOOPBACK"
	if os.Getenv(child) != "1" {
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
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, "data: {\"type\":\"response.completed\"}\n\n", string(body))
}
