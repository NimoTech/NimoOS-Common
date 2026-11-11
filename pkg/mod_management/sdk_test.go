package modmanagement_test

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/NimoTech/NimoOS-Common/external"
	modmanagement "github.com/NimoTech/NimoOS-Common/pkg/mod_management"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeManagement stands in for the gateway and the mod_management service of
// an installed NimoOS. The SDK asks the gateway (whose address it reads from
// <runtime>/management.url) for its port and then calls mod_management on
// localhost at that port, so one loopback server plays both roles and the
// tests need neither root (the real management.url is root-only) nor a
// running system.
type fakeManagement struct {
	runtime    string // directory holding management.url
	port       int
	installed  []string
	installErr string // non-empty: install answers 500 with this message

	mu       sync.Mutex
	installs []string
}

func newFakeManagement(t *testing.T, installed ...string) *fakeManagement {
	t.Helper()
	f := &fakeManagement{installed: installed}
	// A plain switch: go.mod says go 1.21, so ServeMux has no method patterns.
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /ping":
		case "GET /v1/gateway/port":
			writeJSON(w, http.StatusOK, map[string]any{"data": strconv.Itoa(f.port)})
		case "GET /v2/mod_management/modules":
			modules := []map[string]any{}
			for _, name := range f.installed {
				modules = append(modules, map[string]any{"name": name})
			}
			writeJSON(w, http.StatusOK, map[string]any{"data": modules})
		case "GET /v2/mod_management/management/modules":
			writeJSON(w, http.StatusOK, map[string]any{"data": []map[string]any{
				{"name": "doconverter", "title": "Document Converter"},
			}})
		case "POST /v2/mod_management/management/modules":
			var body struct {
				Name string `json:"name"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"message": err.Error()})
				return
			}
			f.mu.Lock()
			f.installs = append(f.installs, body.Name)
			f.mu.Unlock()
			if f.installErr != "" {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"message": f.installErr})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"message": "ok"})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	_, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)
	f.port, err = strconv.Atoi(portStr)
	require.NoError(t, err)
	f.runtime = t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(f.runtime, external.ManagementURLFilename), []byte(srv.URL), 0o600))
	return f
}

func (f *fakeManagement) installRequests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.installs...)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func TestInstallableModules(t *testing.T) {
	f := newFakeManagement(t)
	client, err := modmanagement.NewClient(modmanagement.ModManagementClientOpts{Port: &f.port})
	require.NoError(t, err)
	modules, err := client.InstallableModules()
	require.NoError(t, err)
	require.Len(t, modules, 1)
	assert.Equal(t, "doconverter", modules[0].Name)
	assert.Equal(t, "Document Converter", modules[0].Title)
}

func TestInstallModule(t *testing.T) {
	f := newFakeManagement(t)
	err := modmanagement.RequireModule("doconverter", f.runtime)
	assert.NoError(t, err)
	assert.Equal(t, []string{"doconverter"}, f.installRequests())
}

func TestRequireModuleAlreadyInstalled(t *testing.T) {
	f := newFakeManagement(t, "doconverter")
	err := modmanagement.RequireModule("doconverter", f.runtime)
	assert.NoError(t, err)
	assert.Empty(t, f.installRequests(), "an installed module was installed again")
}

func TestInstallNoExistModule(t *testing.T) {
	f := newFakeManagement(t)
	f.installErr = "module not exist"
	err := modmanagement.RequireModule("abc", f.runtime)
	assert.ErrorIs(t, err, modmanagement.ErrModuleNoInStore)
	assert.Equal(t, []string{"abc"}, f.installRequests())
}
