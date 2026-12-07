package bridge

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestOpenCodeStopsOnlyOwnedSubagents(t *testing.T) {
	for _, major := range []int{1, 2} {
		t.Run(fmt.Sprint(major), func(t *testing.T) {
			var mu sync.Mutex
			var stopped []string
			fresh := true
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if user, password, ok := r.BasicAuth(); !ok || user != "opencode" || password != "test" {
					w.WriteHeader(401)
					return
				}
				route := strings.Split(r.URL.Path, "/")
				switch {
				case r.URL.Path == "/api/session" || strings.HasSuffix(r.URL.Path, "/children"):
					parent := r.URL.Query().Get("parentID")
					if major == 1 {
						parent = route[2]
					}
					list := []openCodeChild{}
					if !fresh && parent == "ses_parent" && r.URL.Query().Get("cursor") == "" {
						list = append(list, openCodeChild{"ses_child", parent})
					}
					if major == 1 {
						writeJSON(w, 200, list)
					} else {
						response := map[string]any{"data": list}
						if len(list) > 0 {
							response["cursor"] = map[string]string{"next": "after-child"}
						}
						writeJSON(w, 200, response)
					}
				case strings.HasSuffix(r.URL.Path, "/interrupt") || strings.HasSuffix(r.URL.Path, "/abort"):
					stopped = append(stopped, route[len(route)-2])
					if major == 1 {
						writeJSON(w, 200, true)
					} else {
						writeJSON(w, 200, map[string]bool{"interrupted": true})
					}
				default:
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			session := openCodeServer{client: server.Client(), endpoint: server.URL, password: "test", session: "ses_parent", major: major}
			if err := session.checkDelegation(t.Context()); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			stopped = nil
			fresh = false
			mu.Unlock()
			session.stopDelegation(t.Context())
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(stopped, []string{"ses_parent", "ses_child", "ses_parent"}) {
				t.Fatalf("wrong sessions interrupted: %v", stopped)
			}
		})
	}
}
