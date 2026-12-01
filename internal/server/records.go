package server

import (
	"context"
	"net/http"
	"strconv"

	core "github.com/abjelosevic88/pocket-homelab-core/sdk"
)

// records is the route of listed fields (pocket:records, docs/records.md in
// pocket-homelab-core): what a reader that only analyses (Pocket Insights)
// may read of the person's clips, metadata only. Never the text of a clip
// or a snippet, a clip's title (the clipboard history holds passwords and
// codes), a link itself, or an image or file: a copied link and a quicklink
// give only their site.
var records = &core.Records{
	Schema: "1",
	Meta: func(r *http.Request) (map[string]any, error) {
		return map[string]any{"app": "pocket-clips", "version": Version}, nil
	},
	Kinds: []core.RecordKind{
		{
			Kind: "clip",
			Fields: []string{"id", "kind", "domain", "source_app", "bytes", "chars", "words", "lines", "pinned", "copy_count",
				"first_copied_at", "last_copied_at"},
			List: listed(func(s *Server, r *http.Request, uid int64) (map[string]any, error) {
				list, err := s.store.RecordClips(r.Context(), uid)
				out := make(map[string]any, len(list))
				for _, x := range list {
					out[strconv.FormatInt(x.ID, 10)] = x
				}
				return out, err
			}),
		},
		{
			Kind: "snippet",
			Fields: []string{"id", "name", "keyword", "folder", "chars", "shared", "pinned", "use_count", "last_used_at",
				"created_at", "updated_at"},
			List: listed(func(s *Server, r *http.Request, uid int64) (map[string]any, error) {
				list, err := s.store.RecordSnippets(r.Context(), uid)
				out := make(map[string]any, len(list))
				for _, x := range list {
					out[strconv.FormatInt(x.ID, 10)] = x
				}
				return out, err
			}),
		},
		{
			Kind: "quicklink",
			Fields: []string{"id", "name", "keyword", "domain", "open_with", "folder", "shared", "pinned", "use_count", "last_used_at",
				"created_at", "updated_at"},
			List: listed(func(s *Server, r *http.Request, uid int64) (map[string]any, error) {
				list, err := s.store.RecordQuicklinks(r.Context(), uid)
				out := make(map[string]any, len(list))
				for _, x := range list {
					out[strconv.FormatInt(x.ID, 10)] = x
				}
				return out, err
			}),
		},
	},
}

// listed runs a kind's listing as the person the request acts for (the
// server comes with the request, set by handleRecords).
func listed(f func(s *Server, r *http.Request, uid int64) (map[string]any, error)) func(r *http.Request) (map[string]any, error) {
	return func(r *http.Request) (map[string]any, error) {
		s, _ := r.Context().Value(recordsServerKey{}).(*Server)
		u := userFrom(r.Context())
		if s == nil || u == nil {
			return map[string]any{}, nil
		}
		return f(s, r, u.ID)
	}
}

type recordsServerKey struct{}

// handleRecords serves GET /api/v1/pocket/records for the signed-in person
// or the link's person.
func (s *Server) handleRecords(w http.ResponseWriter, r *http.Request) {
	records.Handler()(w, r.WithContext(context.WithValue(r.Context(), recordsServerKey{}, s)))
}
