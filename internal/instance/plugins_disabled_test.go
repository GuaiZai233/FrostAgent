//go:build !plugins

package instance

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPluginManagementUnavailableByDefault(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "no-plugins").ID
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		w := httptest.NewRecorder()
		m.ServeHTTP(w, httptest.NewRequest(method, "/api/instances/"+id+"/plugins", nil))
		if w.Code != http.StatusNotFound {
			t.Fatal(method, w.Code)
		}
	}
}
