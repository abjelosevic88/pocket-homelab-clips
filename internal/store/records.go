package store

import (
	"context"
	"net/url"
	"strings"
)

// The records route (pocket:records, server/records.go) lists metadata
// only. These queries never select a clip's or a snippet's text: a copied
// link is read only to keep its site (the host), and a snippet only to count
// its characters.

// ClipRecord is one clipboard history entry, metadata only.
type ClipRecord struct {
	ID            int64  `json:"id"`
	Kind          string `json:"kind"`
	Domain        string `json:"domain"` // the site of a copied link ("" for other kinds)
	SourceApp     string `json:"source_app"`
	Bytes         int64  `json:"bytes"`
	Chars         int    `json:"chars"`
	Words         int    `json:"words"`
	Lines         int    `json:"lines"`
	Pinned        bool   `json:"pinned"`
	CopyCount     int    `json:"copy_count"`
	FirstCopiedAt string `json:"first_copied_at"`
	LastCopiedAt  string `json:"last_copied_at"`
}

// SnippetRecord is one of the person's own snippets, without its text.
type SnippetRecord struct {
	ID         int64   `json:"id"`
	Name       string  `json:"name"`
	Keyword    string  `json:"keyword"`
	Folder     string  `json:"folder"`
	Chars      int     `json:"chars"`
	Shared     bool    `json:"shared"`
	Pinned     bool    `json:"pinned"`
	UseCount   int     `json:"use_count"`
	LastUsedAt *string `json:"last_used_at"`
	CreatedAt  string  `json:"created_at"`
	UpdatedAt  string  `json:"updated_at"`
}

// QuicklinkRecord is one of the person's own quicklinks, with the link's
// site only (never the link: it may carry a query or a token).
type QuicklinkRecord struct {
	ID         int64   `json:"id"`
	Name       string  `json:"name"`
	Keyword    string  `json:"keyword"`
	Domain     string  `json:"domain"`
	OpenWith   string  `json:"open_with"`
	Folder     string  `json:"folder"`
	Shared     bool    `json:"shared"`
	Pinned     bool    `json:"pinned"`
	UseCount   int     `json:"use_count"`
	LastUsedAt *string `json:"last_used_at"`
	CreatedAt  string  `json:"created_at"`
	UpdatedAt  string  `json:"updated_at"`
}

// LinkDomain is the host of a link ("www." dropped), or "" when it has none.
func LinkDomain(link string) string {
	link = strings.TrimSpace(link)
	if link == "" || strings.ContainsAny(link, " \n\r\t") {
		return ""
	}
	if !strings.Contains(link, "://") {
		link = "https://" + link
	}
	u, err := url.Parse(link)
	if err != nil {
		// a placeholder in the query ({Query}) may stop the parser: cut it off
		rest := link[strings.Index(link, "://")+3:]
		if i := strings.IndexAny(rest, "/?#"); i >= 0 {
			rest = rest[:i]
		}
		u = &url.URL{Host: rest}
	}
	h := strings.ToLower(u.Hostname())
	if h == "" && u.Host != "" {
		h = strings.ToLower(u.Host)
	}
	if strings.ContainsAny(h, "{}@") {
		return ""
	}
	return strings.TrimPrefix(h, "www.")
}

// RecordClips lists every clip of the user, metadata only.
func (s *Store) RecordClips(ctx context.Context, userID int64) ([]ClipRecord, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, kind, CASE WHEN kind = 'link' THEN content ELSE '' END, source_app, bytes, chars, words, lines, pinned, copy_count, first_copied_at, last_copied_at
		FROM clips WHERE user_id = ? ORDER BY id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ClipRecord{}
	for rows.Next() {
		var c ClipRecord
		var link string
		var pinned int
		if err := rows.Scan(&c.ID, &c.Kind, &link, &c.SourceApp, &c.Bytes, &c.Chars, &c.Words, &c.Lines, &pinned, &c.CopyCount, &c.FirstCopiedAt, &c.LastCopiedAt); err != nil {
			return nil, err
		}
		c.Pinned = pinned == 1
		c.Domain = LinkDomain(link)
		out = append(out, c)
	}
	return out, rows.Err()
}

// RecordSnippets lists every snippet the user owns (not others' shared
// ones), without their text.
func (s *Store) RecordSnippets(ctx context.Context, userID int64) ([]SnippetRecord, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, name, keyword, folder, length(content), shared, pinned, use_count, last_used_at, created_at, updated_at
		FROM snippets WHERE user_id = ? ORDER BY id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SnippetRecord{}
	for rows.Next() {
		var x SnippetRecord
		var shared, pinned int
		if err := rows.Scan(&x.ID, &x.Name, &x.Keyword, &x.Folder, &x.Chars, &shared, &pinned, &x.UseCount, &x.LastUsedAt, &x.CreatedAt, &x.UpdatedAt); err != nil {
			return nil, err
		}
		x.Shared, x.Pinned = shared == 1, pinned == 1
		out = append(out, x)
	}
	return out, rows.Err()
}

// RecordQuicklinks lists every quicklink the user owns, with the link's
// site only.
func (s *Store) RecordQuicklinks(ctx context.Context, userID int64) ([]QuicklinkRecord, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, name, keyword, link, open_with, folder, shared, pinned, use_count, last_used_at, created_at, updated_at
		FROM quicklinks WHERE user_id = ? ORDER BY id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []QuicklinkRecord{}
	for rows.Next() {
		var x QuicklinkRecord
		var link string
		var shared, pinned int
		if err := rows.Scan(&x.ID, &x.Name, &x.Keyword, &link, &x.OpenWith, &x.Folder, &shared, &pinned, &x.UseCount, &x.LastUsedAt, &x.CreatedAt, &x.UpdatedAt); err != nil {
			return nil, err
		}
		x.Shared, x.Pinned = shared == 1, pinned == 1
		x.Domain = LinkDomain(link)
		out = append(out, x)
	}
	return out, rows.Err()
}
