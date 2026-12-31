package nutanix

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pagedStub serves total entities in pages of pageSize, in the metadata shape of the
// requested API version, and records the pages it was asked for.
func pagedStub(t *testing.T, v1 bool, total, pageSize int) (*httptest.Server, func() []string) {
	t.Helper()

	var mu sync.Mutex
	var pages []string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		mu.Lock()
		pages = append(pages, page)
		mu.Unlock()

		n := 1
		_, _ = fmt.Sscanf(page, "%d", &n)
		start := (n - 1) * pageSize
		end := start + pageSize
		if end > total {
			end = total
		}

		entities := make([]map[string]interface{}, 0, pageSize)
		for i := start; i < end; i++ {
			entities = append(entities, map[string]interface{}{"uuid": fmt.Sprintf("uuid-%d", i)})
		}

		meta := map[string]interface{}{"count": pageSize, "page": n}
		if v1 {
			meta["endIndex"], meta["grandTotalEntities"], meta["startIndex"], meta["totalEntities"] = end, total, start, total
		} else {
			meta["end_index"], meta["grand_total_entities"], meta["start_index"], meta["total_entities"] = end, total, start, total
		}

		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(map[string]interface{}{"entities": entities, "metadata": meta}))
	}))
	t.Cleanup(server.Close)

	return server, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), pages...)
	}
}

// Pages are fetched, decoded and released one at a time: a page's buffered body must
// not be held until the whole inventory has been walked.
func TestFetchAllPagesWalksEveryPage(t *testing.T) {
	for _, tc := range []struct {
		name string
		v1   bool
		call func(g *Nutanix) ([]interface{}, error)
	}{
		{"v2", false, func(g *Nutanix) ([]interface{}, error) { return g.fetchAllPagesV2("/vms", nil) }},
		{"v1", true, func(g *Nutanix) ([]interface{}, error) { return g.fetchAllPagesV1("/vms", nil) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetHealth()

			const total, pageSize = 250, 100
			server, pages := pagedStub(t, tc.v1, total, pageSize)

			entities, err := tc.call(NewNutanix(server.URL, "user", "pass", 5))
			require.NoError(t, err)
			require.Len(t, entities, total)

			assert.Equal(t, []string{"1", "2", "3"}, pages(), "every page is requested once, in order")

			first := entities[0].(map[string]interface{})
			last := entities[total-1].(map[string]interface{})
			assert.Equal(t, "uuid-0", first["uuid"])
			assert.Equal(t, fmt.Sprintf("uuid-%d", total-1), last["uuid"], "later pages are appended, not dropped")

			h := getHealth(server.URL)
			h.mu.RLock()
			defer h.mu.RUnlock()
			assert.Equal(t, uint64(3), h.successAPICalls, "one request per page")
		})
	}
}

func TestFetchAllPagesReportsRequestFailure(t *testing.T) {
	resetHealth()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.RawQuery, "page=2") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"entities":[{"uuid":"uuid-0"}],"metadata":{"count":1,"page":1,"end_index":1,"grand_total_entities":2,"start_index":0,"total_entities":2}}`))
	}))
	defer server.Close()

	_, err := NewNutanix(server.URL, "user", "pass", 5).fetchAllPagesV2("/vms", nil)
	require.Error(t, err, "a page that fails fails the whole fetch rather than returning a short list")
	assert.Contains(t, GetLastError(server.URL), "Server error (HTTP 500)")
}
