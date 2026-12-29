package server_test

import (
	"net/http"
	"testing"

	"github.com/gorevds/litemlflow/internal/config"
)

func TestListPromptAliases(t *testing.T) {
	ts, _ := newTestServer(t, config.Config{})
	c := client{t, ts}
	const p = "/api/v1/prompts"
	for _, text := range []string{"one", "two"} {
		if st, body := c.do("POST", p, `{"name":"team/a","content":"`+text+`"}`); st != http.StatusOK {
			t.Fatalf("create: %d %v", st, body)
		}
	}
	if st, body := c.do("GET", p+"/team%2Fa/aliases", ""); st != http.StatusOK || len(body["aliases"].(map[string]any)) != 0 {
		t.Fatalf("no aliases yet: %d %v", st, body)
	}
	for _, b := range []string{`{"alias":"production","version":1}`, `{"alias":"candidate","version":2}`, `{"alias":"production","version":2}`} {
		if st, body := c.do("POST", p+"/team%2Fa/aliases", b); st != http.StatusOK {
			t.Fatalf("set %s: %d %v", b, st, body)
		}
	}
	_, body := c.do("GET", p+"/team%2Fa/aliases", "")
	got := body["aliases"].(map[string]any)
	if len(got) != 2 || got["production"] != 2.0 || got["candidate"] != 2.0 {
		t.Fatalf("aliases = %v", got)
	}
}
