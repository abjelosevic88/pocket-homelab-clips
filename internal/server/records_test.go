package server

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/abjelosevic88/pocket-homelab-clips/internal/store"
	core "github.com/abjelosevic88/pocket-homelab-core/sdk"
)

// The records route (pocket:records) sends Alice's clips, snippets and
// quicklinks cut down to the listed fields: never Bob's, never a clip's or a
// snippet's text, a clip's title or a link itself. Only a pocket:records link
// reaches it, and that link reaches nothing else.
func TestRecordsContract(t *testing.T) {
	h := newPerUserHarness(t)
	h.create(h.aliceS, "/api/v1/clips", map[string]any{"content": "hunter2-zebra-password", "title": "Bank login secret-title", "source_app": "Firefox"})
	h.create(h.aliceS, "/api/v1/clips", map[string]any{"content": "https://www.example.org/articles/42?token=tok-secret-77", "source_app": "Safari"})
	h.create(h.aliceS, "/api/v1/clips", map[string]any{"content": "Meeting moved to three.\nBring the demo deck.", "source_app": "Mail"})
	h.create(h.aliceS, "/api/v1/snippets", map[string]any{"name": "Email signature", "keyword": "sig", "folder": "Work", "content": "Kind regards, zebra-body-text"})
	h.create(h.aliceS, "/api/v1/snippets", map[string]any{"name": "Thank you note", "folder": "Personal", "content": "Thanks so much for {argument name=\"what\"}!"})
	h.create(h.aliceS, "/api/v1/quicklinks", map[string]any{"name": "Search docs", "keyword": "d", "folder": "Dev", "link": "https://docs.example.com/search?q={Query}&key=qk-secret"})
	h.create(h.bobS, "/api/v1/snippets", map[string]any{"name": "Bob own", "content": "bob-only-text"})
	h.create(h.bobS, "/api/v1/clips", map[string]any{"content": "bob-copied-thing", "source_app": "Terminal"})
	// fixed dates for a stable fixture, and a use of each
	for _, q := range []string{
		`UPDATE clips SET first_copied_at = '2026-11-28T09:15:00.000Z', last_copied_at = '2026-11-30T17:40:00.000Z', copy_count = 3, pinned = 1 WHERE id = 1`,
		`UPDATE clips SET first_copied_at = '2026-11-29T12:00:00.000Z', last_copied_at = '2026-11-29T12:00:00.000Z' WHERE id = 2`,
		`UPDATE clips SET first_copied_at = '2026-12-01T08:05:00.000Z', last_copied_at = '2026-12-01T08:05:00.000Z' WHERE id = 3`,
		`UPDATE snippets SET created_at = '2026-10-02T10:00:00.000Z', updated_at = '2026-11-20T10:00:00.000Z', last_used_at = '2026-11-30T16:00:00.000Z', use_count = 12, pinned = 1 WHERE id = 1`,
		`UPDATE snippets SET created_at = '2026-11-15T10:00:00.000Z', updated_at = '2026-11-15T10:00:00.000Z' WHERE id = 2`,
		`UPDATE quicklinks SET created_at = '2026-09-01T10:00:00.000Z', updated_at = '2026-09-01T10:00:00.000Z', last_used_at = '2026-11-29T11:00:00.000Z', use_count = 4 WHERE id = 1`,
	} {
		if _, err := h.st.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}

	code, body := h.do(bearer("pcx_alice_records"), "GET", core.RecordsPath, nil)
	if code != 200 {
		t.Fatalf("records: %d %s", code, body)
	}
	if p := os.Getenv("CLIPS_RECORDS_FIXTURE"); p != "" {
		var buf bytes.Buffer
		_ = json.Indent(&buf, body, "", " ")
		if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var out core.RecordList
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	if out.Format != "pocket-records/1" || !out.Filtered || !out.Full || out.Meta["schema_version"] != "1" || out.Meta["app"] != "pocket-clips" {
		t.Fatalf("answer: %s", body)
	}
	paths, kinds := map[string]map[string]bool{}, map[string]int{}
	for _, c := range out.Changes {
		kinds[c.Kind]++
		if paths[c.Kind] == nil {
			paths[c.Kind] = map[string]bool{}
		}
		for _, p := range core.RecordPaths(c.Record) {
			paths[c.Kind][p] = true
		}
	}
	if kinds["clip"] != 3 || kinds["snippet"] != 2 || kinds["quicklink"] != 1 {
		t.Fatalf("kinds %v: %s", kinds, body)
	}
	for kind, fields := range records.Contract() {
		for _, f := range fields {
			if !paths[kind][f] {
				t.Errorf("%s.%s is listed but in no record", kind, f)
			}
		}
	}
	s := string(body)
	for _, want := range []string{`"domain":"example.org"`, `"domain":"docs.example.com"`, `"name":"Email signature"`, `"source_app":"Safari"`} {
		if !strings.Contains(s, want) {
			t.Errorf("answer lacks %s", want)
		}
	}
	for _, never := range []string{"hunter2", "zebra", "secret", "tok-", "Meeting moved", "regards", "Thanks so much", "articles/42", "{Query}", "bob", "Bob", "Terminal"} {
		if strings.Contains(s, never) {
			t.Errorf("answer holds %q: %s", never, s)
		}
	}

	// the link reaches the route and nothing else; other links do not reach it
	for _, c := range []struct {
		p            principal
		method, path string
		want         int
	}{
		{bearer("pcx_alice_records"), "GET", "/api/v1/export", 403},
		{bearer("pcx_alice_records"), "GET", core.PortablePath, 403},
		{bearer("pcx_alice_records"), "GET", "/api/v1/clips", 403},
		{bearer("pcx_alice_records"), "GET", "/api/v1/snippets", 403},
		{bearer("pcx_alice_records"), "GET", core.SearchPath + "?q=sig", 403},
		{bearer("pcx_alice_export"), "GET", core.RecordsPath, 403},
		{bearer("pcx_alice_search"), "GET", core.RecordsPath, 403},
		{bearer("pcx_alice_export"), "GET", "/api/v1/export", 200},
		{h.aliceS, "GET", core.RecordsPath, 200},
	} {
		if code, out := h.do(c.p, c.method, c.path, nil); code != c.want {
			t.Errorf("%s %s %s → %d, want %d (%s)", c.p.name, c.method, c.path, code, c.want, out)
		}
	}
	// Bob sees only his own
	_, bob := h.do(h.bobS, "GET", core.RecordsPath, nil)
	if !strings.Contains(string(bob), "Bob own") || strings.Contains(string(bob), "Email signature") || strings.Contains(string(bob), "bob-") {
		t.Errorf("bob's records: %s", bob)
	}
}

func TestLinkDomain(t *testing.T) {
	for in, want := range map[string]string{
		"https://www.Example.org/a?b=c":                 "example.org",
		"https://docs.example.com/search?q={Query}&k=1": "docs.example.com",
		"example.net/path":                              "example.net",
		"https://user:pw@host.example/x":                "host.example",
		"https://{sub}.example.com/":                    "",
		"not a link":                                    "",
		"":                                              "",
	} {
		if got := store.LinkDomain(in); got != want {
			t.Errorf("LinkDomain(%q) = %q, want %q", in, got, want)
		}
	}
}
