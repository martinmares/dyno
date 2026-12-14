package server

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mares/dyno/internal/comments"
	"github.com/mares/dyno/internal/config"
	"github.com/mares/dyno/internal/library"
	"github.com/mares/dyno/internal/markdown"
	"github.com/mares/dyno/internal/navigation"
	"github.com/mares/dyno/internal/search"
)

func newTestServer(t *testing.T, options ...func(*Config)) *Server {
	t.Helper()

	siteRoot := t.TempDir()
	contentDir := filepath.Join(siteRoot, "site")
	writeTestFile(t, filepath.Join(contentDir, "index.md"), "# Home\n\nWelcome.\n")
	writeTestFile(t, filepath.Join(contentDir, "guides", "api-widget.md"), "# API Widget\n\n## Syntaxe\n\nText about dyno.\n\n```api\nGET https://example.com/get\n```\n")

	cfg := &config.SiteConfig{Title: "Test Docs"}
	basePath := ""
	cfg.BasePath = &basePath
	cfg.Defaults()

	nav, err := navigation.BuildTree(contentDir, cfg.GetBasePath())
	if err != nil {
		t.Fatal(err)
	}
	renderer, err := markdown.NewRenderer()
	if err != nil {
		t.Fatal(err)
	}
	idx, err := search.BuildIndex(nav, func(src string) (string, error) {
		return renderer.ToPlainText([]byte(src))
	})
	if err != nil {
		t.Fatal(err)
	}

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	staticFS := os.DirFS(repoRoot)
	serverConfig := Config{
		SiteRoot:   siteRoot,
		ContentDir: contentDir,
		DevMode:    true,
		SiteCfg:    cfg,
	}
	for _, option := range options {
		option(&serverConfig)
	}
	srv, err := New(serverConfig, staticFS, nav, idx, renderer)
	if err != nil {
		t.Fatal(err)
	}
	return srv
}

func writeTestFile(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestHealthEndpoints(t *testing.T) {
	srv := newTestServer(t)
	handler := srv.Handler()

	for _, path := range []string{"/health", "/healthz", "/livez", "/readyz"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s returned %d", path, rec.Code)
		}
		if strings.TrimSpace(rec.Body.String()) != "OK" {
			t.Fatalf("%s returned unexpected body %q", path, rec.Body.String())
		}
	}
}

func TestFileDownloadCardAndAttachment(t *testing.T) {
	srv := newTestServer(t)
	dashboard := `{"title":"TSM"}`
	writeTestFile(t, filepath.Join(srv.contentDir, "_downloads", "prometheus", "tsm-dashboard.json"), dashboard)
	writeTestFile(t, filepath.Join(srv.contentDir, "download.md"), "# Download\n\n```file-download\nprometheus/tsm-dashboard.json\n```\n")
	nav, err := navigation.BuildTree(srv.contentDir, srv.basePath)
	if err != nil {
		t.Fatal(err)
	}
	srv.nav = nav

	handler := srv.Handler()
	pageReq := httptest.NewRequest(http.MethodGet, "/download", nil)
	pageRec := httptest.NewRecorder()
	handler.ServeHTTP(pageRec, pageReq)
	if pageRec.Code != http.StatusOK {
		t.Fatalf("page returned %d", pageRec.Code)
	}
	body := pageRec.Body.String()
	for _, want := range []string{"tsm-dashboard.json", "application/json", "15 B", `href="/_download/prometheus/tsm-dashboard.json"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("page does not contain %q: %s", want, body)
		}
	}

	downloadReq := httptest.NewRequest(http.MethodGet, "/_download/prometheus/tsm-dashboard.json", nil)
	downloadRec := httptest.NewRecorder()
	handler.ServeHTTP(downloadRec, downloadReq)
	if downloadRec.Code != http.StatusOK || downloadRec.Body.String() != dashboard {
		t.Fatalf("unexpected download response: status=%d body=%q", downloadRec.Code, downloadRec.Body.String())
	}
	if got := downloadRec.Header().Get("Content-Disposition"); !strings.Contains(got, "attachment") || !strings.Contains(got, "tsm-dashboard.json") {
		t.Fatalf("unexpected content disposition %q", got)
	}
	if got := downloadRec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("unexpected X-Content-Type-Options %q", got)
	}
}

func TestFileDownloadsCannotEscapeOrBypassAttachmentRoute(t *testing.T) {
	srv := newTestServer(t)
	writeTestFile(t, filepath.Join(srv.contentDir, "_downloads", "safe.json"), "{}")
	handler := srv.Handler()

	for _, requestPath := range []string{"/_downloads/safe.json", "/downloads/safe.json"} {
		req := httptest.NewRequest(http.MethodGet, requestPath, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("expected %s to be unavailable outside download route, got %d", requestPath, rec.Code)
		}
	}

	if _, _, err := srv.resolveDownloadFile("../index.md"); err == nil {
		t.Fatal("expected traversal outside _downloads to fail")
	}
}

func TestPageRendersExternalRefs(t *testing.T) {
	srv := newTestServer(t)
	writeTestFile(t, filepath.Join(srv.contentDir, "linked.md"), `---
title: Linked
external_refs:
  - id: PROJ128
    label: Project PROJ128
    url: https://projects.example.test/PROJ128
    type: project
---
# Linked

Body.
`)
	nav, err := navigation.BuildTree(srv.contentDir, srv.basePath)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := search.BuildIndex(nav, func(src string) (string, error) {
		return srv.renderer.ToPlainText([]byte(src))
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.Reload(nav, idx)

	req := httptest.NewRequest(http.MethodGet, "/linked", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Links") {
		t.Fatalf("expected external refs heading, got: %s", body)
	}
	if !strings.Contains(body, `href="https://projects.example.test/PROJ128"`) {
		t.Fatalf("expected external ref URL, got: %s", body)
	}
	if !strings.Contains(body, `target="_blank"`) || !strings.Contains(body, `rel="noopener noreferrer"`) {
		t.Fatalf("expected safe new-window link, got: %s", body)
	}
}

func TestMetadataFilterPrunesNavigationAndSearch(t *testing.T) {
	srv := newTestServer(t)
	srv.siteCfg.Frontmatter = config.FrontmatterConfig{Fields: map[string]config.FrontmatterFieldConfig{
		"owner": {Label: "Owner", Type: "text", Filterable: true},
	}}
	writeTestFile(t, filepath.Join(srv.contentDir, "guides", "api-widget.md"), "---\nowner: alice\n---\n# API Widget\n\nVisible needle.\n")
	writeTestFile(t, filepath.Join(srv.contentDir, "guides", "internal.md"), "---\nowner: bob\n---\n# Internal\n\nHidden needle.\n")
	nav, err := navigation.BuildTree(srv.contentDir, srv.basePath)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := search.BuildIndex(nav, func(src string) (string, error) {
		return srv.renderer.ToPlainText([]byte(src))
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.Reload(nav, idx)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/guides/api-widget?meta.owner=alice", nil)
	srv.Handler().ServeHTTP(rec, req)
	body := rec.Body.String()
	if !strings.Contains(body, `name="meta.owner"`) || !strings.Contains(body, `value="alice" checked`) {
		t.Fatalf("expected selected owner facet, got: %s", body)
	}
	for _, marker := range []string{`data-metadata-filters-open`, `id="metadata-filter-dialog"`, `Apply filters`, `Remove filter: Owner: alice`} {
		if !strings.Contains(body, marker) {
			t.Fatalf("missing metadata modal control %q", marker)
		}
	}
	if strings.Contains(body, `hx-include="#metadata-filters"`) || strings.Contains(body, `hx-trigger="change"`) {
		t.Fatal("draft filters must not be automatically applied or included in quick search")
	}
	if strings.Contains(body, `/guides/internal`) {
		t.Fatalf("filtered navigation must hide Bob's page, got: %s", body)
	}
	if !strings.Contains(body, `/guides/api-widget?meta.owner=alice`) {
		t.Fatalf("navigation must preserve active filters, got: %s", body)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/guides/api-widget?meta.owner=alice", nil)
	req.Header.Set("HX-Request", "true")
	srv.Handler().ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `id="metadata-filter-dialog-container" hx-swap-oob="innerHTML"`) {
		t.Fatal("HTMX navigation must refresh the filter dialog outside the sidebar")
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/_search?q=needle&meta.owner=alice", nil)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `name="q" value="needle"`) || !strings.Contains(rec.Body.String(), `data-metadata-filters-open`) {
		t.Fatal("full search must expose filters and preserve the search query")
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/_search?q=needle&meta.owner=alice", nil)
	req.Header.Set("HX-Request", "true")
	srv.Handler().ServeHTTP(rec, req)
	if strings.Contains(rec.Body.String(), "Hidden") || !strings.Contains(rec.Body.String(), "Visible <mark>needle</mark>") {
		t.Fatalf("search must use the metadata filter, got: %s", rec.Body.String())
	}
}

func TestMetadataFilterSurvivesHTMXGraphAndBacklinkNavigation(t *testing.T) {
	srv := newTestServer(t)
	srv.siteCfg.Frontmatter = config.FrontmatterConfig{Fields: map[string]config.FrontmatterFieldConfig{
		"document-owner": {Label: "Document owner", Type: "text", Filterable: true},
	}}
	writeTestFile(t, filepath.Join(srv.contentDir, "guides", "source.md"), "---\ndocument-owner: martin.mares@datalite.cz\n---\n# Source\n\n[Target](./target.md)\n")
	writeTestFile(t, filepath.Join(srv.contentDir, "guides", "target.md"), "---\ndocument-owner: martin.mares@datalite.cz\n---\n# Target\n")
	nav, err := navigation.BuildTree(srv.contentDir, srv.basePath)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := search.BuildIndex(nav, func(src string) (string, error) {
		return srv.renderer.ToPlainText([]byte(src))
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.Reload(nav, idx)

	filterQuery := "?meta.document-owner=martin.mares%40datalite.cz"
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/guides/source"+filterQuery, nil)
	req.Header.Set("HX-Request", "true")
	srv.Handler().ServeHTTP(rec, req)
	body := rec.Body.String()
	for _, want := range []string{
		`id="ego-graph-btn" hx-swap-oob="outerHTML"`,
		`href="/_graph/guides/source` + filterQuery + `"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("filtered HTMX page must update graph URL with %q, got: %s", want, body)
		}
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/_graph/guides/target"+filterQuery, nil)
	req.Header.Set("HX-Request", "true")
	srv.Handler().ServeHTTP(rec, req)
	if got := rec.Header().Get("HX-Push-Url"); got != "/_graph/guides/target"+filterQuery {
		t.Fatalf("graph lost filter in HX-Push-Url: %q", got)
	}
	body = rec.Body.String()
	if !strings.Contains(body, `href="/guides/source`+filterQuery+`"`) {
		t.Fatalf("graph backlink lost metadata filter, got: %s", body)
	}
}

func TestPrintInformationIncludesSourceFileAndHeadingLinks(t *testing.T) {
	srv := newTestServer(t)
	writeTestFile(t, filepath.Join(srv.contentDir, "index.md"), "---\nrefid: REQ123\ndocument-status: REVISION\ndocument-owner: owner@example.test\nsecret: do-not-print\n---\n# Example\n\n## Introduction\n\n### Details\n\nContent.\n")
	for _, partial := range []bool{false, true} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		if partial {
			req.Header.Set("HX-Request", "true")
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		for _, want := range []string{`data-print-summary`, `data-print-time`, `Printed:`, `Source file:`, `index.md`, `Printed table of contents`, `href="#introduction"`, `dyno-print-toc-nested`} {
			if !strings.Contains(body, want) {
				t.Fatalf("missing %q in print information (partial=%v)", want, partial)
			}
		}
		for _, unwanted := range []string{"REQ123", "REVISION", "owner@example.test", "do-not-print", srv.contentDir, "dyno-print-site"} {
			if strings.Contains(body, unwanted) {
				t.Fatalf("print information must not include %q", unwanted)
			}
		}
	}
	// Real file names, rather than URL slugs or absolute filesystem paths.
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/guides/api-widget", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "guides/api-widget.md") {
		t.Fatalf("missing nested relative source path: %d, %s", rec.Code, rec.Body.String())
	}
}

func TestEditLinkPreservesMetadataQuery(t *testing.T) {
	srv := newTestServer(t)
	srv.editMode = true

	req := httptest.NewRequest(http.MethodGet, "/?meta.document-owner=martin.mares%40datalite.cz", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `href="/_edit/?meta.document-owner=martin.mares%40datalite.cz"`) {
		t.Fatalf("expected edit link to preserve query, got: %s", body)
	}
	if !strings.Contains(body, `aria-label="Edit frontmatter"`) {
		t.Fatalf("expected frontmatter edit button in edit mode, got: %s", body)
	}
}

func TestPageCommentsCanBeAddedAndRendered(t *testing.T) {
	srv := newTestServer(t)
	srv.siteCfg.Comments.DocumentIDField = "comment_id"
	writeTestFile(t, filepath.Join(srv.contentDir, "index.md"), "---\ncomment_id: home\n---\n# Home\n\nWelcome.\n")
	store, err := comments.NewJSONLStore(filepath.Join(t.TempDir(), "comments.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	srv.comments = store
	srv.commentsManagement = "all"
	srv.commentsPath = "/_comments"
	srv.mux.HandleFunc("POST /_comments", srv.addCommentHandler)

	form := strings.NewReader("page_path=/&author=Alice&body=Looks+**good**&anchor=intro&quote=Selected+text")
	req := httptest.NewRequest(http.MethodPost, "/_comments", form)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var first struct {
		comments.Comment
		BodyHTML    string `json:"body_html"`
		CommentHTML string `json:"comment_html"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &first); err != nil {
		t.Fatal(err)
	}
	if first.DocumentID != "home" {
		t.Fatalf("comment used wrong document identity: %#v", first)
	}
	for _, want := range []string{"Reply", "Edit", "Delete", "Show in document", "data-comment-context-link", `href="?comment_context=` + first.ID + `#intro"`} {
		if !strings.Contains(first.CommentHTML, want) {
			t.Fatalf("expected %q in comment html, got: %s", want, first.CommentHTML)
		}
	}
	noteHTML, err := srv.renderCommentHTML(comments.Comment{ID: "page-note", Body: "General note"})
	if err != nil || !strings.Contains(string(noteHTML), "no location") || strings.Contains(string(noteHTML), "data-comment-context-link") {
		t.Fatalf("page note must show that no location is available: %s, %v", noteHTML, err)
	}

	highlightForm := strings.NewReader("page_path=/&kind=highlight&quote=Welcome")
	req = httptest.NewRequest(http.MethodPost, "/_comments", highlightForm)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected highlight 200, got %d: %s", rec.Code, rec.Body.String())
	}

	replyForm := strings.NewReader("page_path=/&parent_id=" + first.ID + "&author=Bob&body=Re:+agreed")
	req = httptest.NewRequest(http.MethodPost, "/_comments", replyForm)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected reply 200, got %d: %s", rec.Code, rec.Body.String())
	}

	updateForm := strings.NewReader("body=Looks+*updated*&author=Alicia")
	req = httptest.NewRequest(http.MethodPatch, "/_comments/"+first.ID+"?page_path=/", updateForm)
	req.SetPathValue("id", first.ID)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	srv.updateCommentHandler(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected update 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var updated struct {
		comments.Comment
		BodyHTML    string `json:"body_html"`
		CommentHTML string `json:"comment_html"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if updated.Author != "Alicia" {
		t.Fatalf("expected updated author, got %#v", updated.Comment)
	}

	req = httptest.NewRequest(http.MethodGet, "/", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected page 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"Comments", "Highlights", "Alicia", "<em>updated</em>", "Selected text", "Bob", "Re: agreed", "RE", `data-comment-highlight`, `data-quote="Welcome"`, `data-annotation-edit`, `data-annotation-delete`, `data-delete-dialog`, "Delete annotation?", `data-comments-copy-prompt`, `data-comments-source="index.md"`, `data-comment-body="`} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected %q in rendered page, got: %s", want, body)
		}
	}
	if strings.Contains(body, `data-annotation-kind="highlight"`) {
		t.Fatalf("highlights must not expose an edit action, got: %s", body)
	}
}

func TestBulkFrontmatterSaveAcceptsMultipartForm(t *testing.T) {
	srv := newTestServer(t)
	srv.editMode = true
	srv.siteCfg.Frontmatter = config.FrontmatterConfig{
		Fields: map[string]config.FrontmatterFieldConfig{
			"document-owner": {Label: "Document owner", Type: "text", Filterable: true},
		},
		Defaults: map[string]any{
			"document-owner": "anonymous",
		},
	}
	original := `---
title: "API Widget"
# Keep this comment.
document-owner: alice
---
# API Widget
`
	writeTestFile(t, filepath.Join(srv.contentDir, "guides", "api-widget.md"), original)
	nav, err := navigation.BuildTree(srv.contentDir, srv.basePath)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := search.BuildIndex(nav, func(src string) (string, error) {
		return srv.renderer.ToPlainText([]byte(src))
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.Reload(nav, idx)

	current, err := os.ReadFile(filepath.Join(srv.contentDir, "guides", "api-widget.md"))
	if err != nil {
		t.Fatal(err)
	}
	rows := []bulkFrontmatterRowPayload{{
		PagePath: "/guides/api-widget",
		Revision: contentRevision(current),
		Values: map[string]string{
			"document-owner": "bob",
		},
	}}
	payload, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("rows", string(payload)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/_edit/frontmatter/bulk/save", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	srv.bulkFrontmatterSaveHandler(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp bulkFrontmatterSaveResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.OK || len(resp.Rows) != 1 || !resp.Rows[0].OK {
		t.Fatalf("unexpected response: %+v", resp)
	}
	updated, err := os.ReadFile(filepath.Join(srv.contentDir, "guides", "api-widget.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(updated)
	for _, want := range []string{
		`title: "API Widget"`,
		`# Keep this comment.`,
		`document-owner: bob`,
		`# API Widget`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("expected %q in updated source, got: %s", want, text)
		}
	}
	if strings.Contains(text, `document-owner: alice`) {
		t.Fatalf("expected only targeted field update, got: %s", text)
	}
}

func TestCommentsDisablePageConditionalNotModified(t *testing.T) {
	srv := newTestServer(t)
	srv.siteCfg.Comments.DocumentIDField = "comment_id"
	writeTestFile(t, filepath.Join(srv.contentDir, "index.md"), "---\ncomment_id: home\n---\n# Home\n")
	store, err := comments.NewJSONLStore(filepath.Join(t.TempDir(), "comments.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	srv.comments = store
	srv.commentsPath = "/_comments"

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("If-None-Match", `"anything"`)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with comments enabled, got %d", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("expected no-store cache control, got %q", got)
	}
}

func TestMetricsEndpoint(t *testing.T) {
	srv := newTestServer(t)
	handler := srv.Handler()

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("warmup request returned %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("metrics returned %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "dyno_http_requests_total") {
		t.Fatalf("expected request counter in metrics output, got: %s", body)
	}
	if !strings.Contains(body, "dyno_page_render_cache_total") {
		t.Fatalf("expected page cache metric in metrics output, got: %s", body)
	}
}

func TestHTMXPageFragmentPreservesQueryAndAvoidsNotModified(t *testing.T) {
	srv := newTestServer(t)
	handler := srv.Handler()

	req := httptest.NewRequest(http.MethodGet, "/guides/api-widget?q=dyno", nil)
	req.Header.Set("HX-Request", "true")
	req.Header.Set("If-None-Match", `"anything"`)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for htmx fragment, got %d", rec.Code)
	}
	if got := rec.Header().Get("HX-Push-Url"); got != "/guides/api-widget?q=dyno" {
		t.Fatalf("unexpected HX-Push-Url %q", got)
	}
	if !strings.Contains(rec.Body.String(), `hx-swap-oob="outerHTML"`) {
		t.Fatalf("expected TOC OOB fragment, got: %s", rec.Body.String())
	}
}

func TestConditionalGetForFullPage(t *testing.T) {
	srv := newTestServer(t)
	handler := srv.Handler()

	req := httptest.NewRequest(http.MethodGet, "/guides/api-widget", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected initial 200, got %d", rec.Code)
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("expected ETag on full page response")
	}

	req2 := httptest.NewRequest(http.MethodGet, "/guides/api-widget", nil)
	req2.Header.Set("If-None-Match", etag)
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusNotModified {
		t.Fatalf("expected 304, got %d", rec2.Code)
	}
}

func TestPageRenderCacheMetrics(t *testing.T) {
	srv := newTestServer(t)
	_, err := srv.getRenderedPage(filepath.Join(srv.contentDir, "guides", "api-widget.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = srv.getRenderedPage(filepath.Join(srv.contentDir, "guides", "api-widget.md"))
	if err != nil {
		t.Fatal(err)
	}

	metricFamilies, err := srv.metrics.registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, mf := range metricFamilies {
		if mf.GetName() != "dyno_page_render_cache_total" {
			continue
		}
		found = true
	}
	if !found {
		t.Fatal("expected page render cache metric family")
	}
}

func TestAssetURLFingerprintingInProd(t *testing.T) {
	srv := newTestServer(t)

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	assetsFS, err := fs.Sub(os.DirFS(repoRoot), "assets")
	if err != nil {
		t.Fatal(err)
	}
	srv.devMode = false
	srv.assetMeta, err = buildAssetManifest(assetsFS)
	if err != nil {
		t.Fatal(err)
	}

	url := srv.assetURL("app.js")
	if !strings.HasPrefix(url, "/assets/app.js?v=") {
		t.Fatalf("unexpected fingerprinted asset url %q", url)
	}
}

func TestFooterUsesBuildMetadata(t *testing.T) {
	srv := newTestServer(t)
	srv.version = "1.2.3"
	srv.commit = "abc1234"

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "© Test Docs · v1.2.3+abc1234") {
		t.Fatalf("expected footer build metadata, got: %s", body)
	}
	if !strings.Contains(body, "/assets/app.css") {
		t.Fatalf("expected app.css stylesheet link, got: %s", body)
	}
	if !strings.Contains(body, "/assets/bulma.min.css") {
		t.Fatalf("expected Bulma stylesheet link, got: %s", body)
	}
	if strings.Contains(body, "tabler.min") || strings.Contains(body, "data-bs-theme") {
		t.Fatalf("unexpected legacy UI dependency, got: %s", body)
	}
	if !strings.Contains(body, "setAttribute('data-theme'") {
		t.Fatalf("expected Bulma theme initialization, got: %s", body)
	}
}

func TestBreadcrumbUsesBulmaContainer(t *testing.T) {
	srv := newTestServer(t)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/guides/api-widget", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, expected := range []string{
		`<nav class="breadcrumb dyno-breadcrumb" aria-label="Breadcrumb">`,
		`<ol>`, `<span aria-current="page">Api Widget</span>`,
		`hx-get="/guides/"`,
	} {
		if !strings.Contains(body, expected) {
			t.Fatalf("missing breadcrumb markup %s", expected)
		}
	}
	if strings.Contains(body, `<ol class="breadcrumb`) {
		t.Fatal("breadcrumb styling must be on the navigation container")
	}
}

func TestDefaultDynoLogoAndCustomBranding(t *testing.T) {
	srv := newTestServer(t)
	if got := srv.faviconURL(); got != srv.assetURL("dyno.svg") {
		t.Fatalf("default favicon = %q", got)
	}
	for _, target := range []string{"/", "/_search?q=dyno"} {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `/assets/dyno.svg#dyno-logo`) {
			t.Fatalf("%s: missing default dinosaur logo", target)
		}
	}
	srv.siteCfg.LogoURL = "https://example.test/logo.svg"
	if got := srv.faviconURL(); got != srv.siteCfg.LogoURL {
		t.Fatalf("custom logo favicon = %q", got)
	}
	srv.siteCfg.Favicon = "/assets/custom-icon.svg"
	if got := srv.faviconURL(); got != srv.assetURL("custom-icon.svg") {
		t.Fatalf("custom favicon = %q", got)
	}
	for _, target := range []string{"/", "/_search?q=dyno"} {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		body := rec.Body.String()
		if !strings.Contains(body, `src="https://example.test/logo.svg"`) || !strings.Contains(body, `href="/assets/custom-icon.svg"`) {
			t.Fatalf("%s: custom branding was not preserved", target)
		}
	}
}

func TestBulmaUIAssetsAndTemplates(t *testing.T) {
	srv := newTestServer(t)
	for _, target := range []string{"/", "/_search?q=API", "/_edit/", "/_git/history", "/_tasks", "/_graph/"} {
		t.Run(target, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, target, nil)
			if target == "/_edit/" {
				srv.editPageHandler(rec, req)
			} else if target == "/_git/history" {
				srv.gitHistoryHandler(rec, req)
			} else {
				srv.Handler().ServeHTTP(rec, req)
			}
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			if !strings.Contains(body, srv.assetURL("bulma.min.css")) || !strings.Contains(body, "setAttribute('data-theme'") {
				t.Fatal("missing local Bulma asset or theme initialization")
			}
			for _, legacy := range []string{"tabler.min", "data-bs-theme", "--tblr-", `class="btn`, `class="form-control`} {
				if strings.Contains(body, legacy) {
					t.Fatalf("legacy UI dependency %q remains", legacy)
				}
			}
		})
	}
	for _, asset := range []string{"bulma.min.css", "app.css", "app.js", "dyno.svg", "syntax.min.js", "editor-visual.min.css", "editor-visual.min.js"} {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, srv.assetURL(asset), nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("asset %s returned %d", asset, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "--tblr-") || strings.Contains(rec.Body.String(), "data-bs-theme") {
			t.Fatalf("legacy theme dependency in asset %s", asset)
		}
	}
}

func TestArticleExpansionIsPartOfShellOnly(t *testing.T) {
	srv := newTestServer(t)
	for _, partial := range []bool{false, true} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		if partial {
			req.Header.Set("HX-Request", "true")
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		want := 1
		if partial {
			want = 0
		}
		for _, id := range []string{`id="document-expand"`, `id="document-expanded"`} {
			if strings.Count(rec.Body.String(), id) != want {
				t.Fatalf("partial=%v: unexpected number of %s", partial, id)
			}
		}
	}
}

func TestDocumentShellKeepsFooterOutsideHTMXTarget(t *testing.T) {
	srv := newTestServer(t)
	for _, partial := range []bool{false, true} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		if partial {
			req.Header.Set("HX-Request", "true")
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d", rec.Code)
		}
		body := rec.Body.String()
		document := strings.Index(body, `class="dyno-document"`)
		footer := strings.Index(body, `<footer class="dyno-screen-only dyno-footer">`)
		if partial {
			if document >= 0 || footer >= 0 {
				t.Fatal("HTMX navigation must replace content, not the document shell")
			}
			continue
		}
		page := strings.Index(body, `id="page-content"`)
		mainEnd := strings.Index(body, "</main>")
		if document < 0 || page <= document || footer <= page || mainEnd <= footer {
			t.Fatal("document content and footer must share the main document surface")
		}
		if !strings.Contains(body[page:footer], "</div>") {
			t.Fatal("footer must remain outside the HTMX content target")
		}
	}
}

func TestSidebarCollapseControlsOnDocumentsAndSearch(t *testing.T) {
	srv := newTestServer(t)
	for _, target := range []string{"/", "/_search?q=dyno"} {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: got %d", target, rec.Code)
		}
		body := rec.Body.String()
		for _, want := range []string{`data-sidebar-collapse`, `aria-controls="sidebar"`, `id="sidebar-content"`, `dyno-sidebar-collapsed:`, `class="dyno-sidebar-footer"`, `dyno-sidebar-restore`} {
			if !strings.Contains(body, want) {
				t.Fatalf("%s: missing %s", target, want)
			}
		}
		if strings.Count(body, `data-sidebar-collapse`) != 2 {
			t.Fatalf("%s: expected collapse and external restore controls", target)
		}
		sidebarEnd := strings.Index(body[strings.Index(body, `id="sidebar"`):], "</aside>") + strings.Index(body, `id="sidebar"`)
		if strings.Index(body, `class="button dyno-icon-button dyno-sidebar-restore`) < sidebarEnd {
			t.Fatalf("%s: restore button must be outside the hidden sidebar", target)
		}
		if strings.Index(body, `class="dyno-sidebar-footer"`) < strings.Index(body, `id="sidebar-content"`) {
			t.Fatalf("%s: collapse footer precedes navigation content", target)
		}
	}
}

func TestSidebarSectionsHaveIndependentToggleAndTitleTooltips(t *testing.T) {
	srv := newTestServer(t)
	writeTestFile(t, filepath.Join(srv.contentDir, "guides", "index.md"), "# Guides\n")
	nav, err := navigation.BuildTree(srv.contentDir, srv.basePath)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := search.BuildIndex(nav, func(src string) (string, error) {
		return srv.renderer.ToPlainText([]byte(src))
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.Reload(nav, idx)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`data-nav-section data-nav-depth="0" data-nav-path="/guides/"`,
		`data-nav-toggle aria-expanded="true"`,
		`class="dyno-nav-toggle`,
		`class="dyno-nav-children"`,
		`data-nav-expand-all`,
		`data-sidebar-collapse`,
		`aria-controls="sidebar"`,
		`id="sidebar-content"`,
		`dyno-sidebar-collapsed:`,
		`Expand all`,
		`aria-controls="nav-children-%2Fguides%2F"`,
		`title="Guides"`,
		`data-nav-depth="1"`,
		`title="Api Widget"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected sidebar markup %q, got: %s", want, body)
		}
	}
}

func TestSyntheticIndexForMissingIndexPage(t *testing.T) {
	siteRoot := t.TempDir()
	contentDir := filepath.Join(siteRoot, "wiki")
	writeTestFile(t, filepath.Join(contentDir, "guides", "getting-started.md"), "# Getting Started\n\nHello.\n")

	cfg := &config.SiteConfig{Title: "Wiki Docs"}
	basePath := ""
	cfg.BasePath = &basePath
	cfg.Defaults()

	nav, err := navigation.BuildTree(contentDir, cfg.GetBasePath())
	if err != nil {
		t.Fatal(err)
	}
	renderer, err := markdown.NewRenderer()
	if err != nil {
		t.Fatal(err)
	}
	idx, err := search.BuildIndex(nav, func(src string) (string, error) {
		return renderer.ToPlainText([]byte(src))
	})
	if err != nil {
		t.Fatal(err)
	}

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	staticFS := os.DirFS(repoRoot)
	srv, err := New(Config{
		SiteRoot:   siteRoot,
		ContentDir: contentDir,
		DevMode:    true,
		SiteCfg:    cfg,
	}, staticFS, nav, idx, renderer)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/guides/", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "This section has no <code>index.md</code>, <code>README.md</code>, or <code>_group.md</code>") {
		t.Fatalf("expected synthetic index note, got: %s", body)
	}
	if !strings.Contains(body, "/guides/getting-started") {
		t.Fatalf("expected child page link, got: %s", body)
	}
}

func TestRewriteMDLinksUsesSourceFileAndDirectoryFallback(t *testing.T) {
	srv := newTestServer(t)
	landing := filepath.Join(srv.contentDir, "detail-design", "platformizace", "README.md")
	targetDir := filepath.Join(srv.contentDir, "detail-design", "platformizace", "REQ0122859 - Uživatelské požadavky (BRD)")
	writeTestFile(t, landing, "# Platformizace\n")
	writeTestFile(t, filepath.Join(targetDir, "_group.md"), "# Requirements\n")

	nav, err := navigation.BuildTree(srv.contentDir, srv.basePath)
	if err != nil {
		t.Fatal(err)
	}
	srv.nav = nav

	got := srv.rewriteMDLinks(
		`<a href="REQ0122859%20-%20U%C5%BEivatelsk%C3%A9%20po%C5%BEadavky%20(BRD)/REQ0122859%20-%20U%C5%BEivatelsk%C3%A9%20po%C5%BEadavky%20(BRD).md">BRD</a>`,
		landing,
	)
	want := `href="/detail-design/platformizace/req0122859-uzivatelske-pozadavky-brd/"`
	if !strings.Contains(got, want) {
		t.Fatalf("expected directory landing URL %s, got %s", want, got)
	}
}

func TestHiddenMarkdownFileIsRenderedInsteadOfServedAsSource(t *testing.T) {
	srv := newTestServer(t)
	writeTestFile(t, filepath.Join(srv.contentDir, "index.md"), "# Home\n")
	hidden := filepath.Join(srv.contentDir, "_model", "core", "dms", "Komentáře.md")
	writeTestFile(t, hidden, "# Komentáře\n\nRendered content.\n")

	req := httptest.NewRequest(http.MethodGet, "/_model/core/dms/Koment%C3%A1%C5%99e.md", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected rendered hidden Markdown page, got status %d and body %q", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Rendered content.") || !strings.Contains(body, "dyno-page-content") {
		t.Fatalf("expected HTML document response, got: %s", body)
	}
	if strings.Contains(body, "# Komentáře") {
		t.Fatalf("expected Markdown source not to be served, got: %s", body)
	}
}

func TestLibrarySearchUsesBasePath(t *testing.T) {
	rootA := t.TempDir()
	rootB := t.TempDir()
	contentA := filepath.Join(rootA, "wiki-a")
	contentB := filepath.Join(rootB, "wiki-b")

	writeTestFile(t, filepath.Join(contentA, "index.md"), "# Alpha\n\nShared term.\n")
	writeTestFile(t, filepath.Join(contentA, "guides", "first.md"), "---\nowner: alice\n---\n# First\n\nLibrary search target alpha.\n")
	writeTestFile(t, filepath.Join(contentB, "index.md"), "# Beta\n\nOther docs.\n")
	writeTestFile(t, filepath.Join(contentB, "guides", "second.md"), "---\nowner: bob\n---\n# Second\n\nAnother alpha match.\n")

	cfgA := "title: Alpha Docs\nslug: alpha\nbase_path: /docs\ncard:\n  label: Tools\n  links:\n    - title: First tool\n      path: alpha/guides/first\nfrontmatter:\n  fields:\n    owner:\n      filterable: true\n"
	cfgB := "title: Beta Docs\nslug: beta\nfrontmatter:\n  fields:\n    owner:\n      filterable: true\n"
	writeTestFile(t, filepath.Join(contentA, "dyno.yaml"), cfgA)
	writeTestFile(t, filepath.Join(contentB, "dyno.yaml"), cfgB)

	renderer, err := markdown.NewRenderer()
	if err != nil {
		t.Fatal(err)
	}
	plainText := func(src string) (string, error) {
		return renderer.ToPlainText([]byte(src))
	}

	bookA, err := library.Load(contentA, "/docs", plainText, nil)
	if err != nil {
		t.Fatal(err)
	}
	bookB, err := library.Load(contentB, "/docs", plainText, nil)
	if err != nil {
		t.Fatal(err)
	}

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	staticFS := os.DirFS(repoRoot)
	ls, err := NewLibrary(LibraryConfig{
		Title:    "Library",
		LogoText: "Dyno",
		BasePath: "/docs",
		DevMode:  true,
	}, staticFS, []*library.Book{bookA, bookB}, renderer)
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/docs/", nil)
	ls.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected dashboard 200, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `hx-get="/docs/_search"`) {
		t.Fatalf("expected dashboard search to use base path, got: %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `id="metadata-filters"`) {
		t.Fatalf("library dashboard must not render global metadata filters, got: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `href="/docs/alpha/guides/first"`) || !strings.Contains(rec.Body.String(), "First tool") {
		t.Fatalf("library dashboard must render configured direct card links, got: %s", rec.Body.String())
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/docs/?meta.owner=alice", nil)
	ls.Handler().ServeHTTP(rec, req)
	// Pin sources still describe every book; only the visible cards are filtered.
	if !strings.Contains(rec.Body.String(), ">Alpha Docs</a>") || strings.Contains(rec.Body.String(), ">Beta Docs</a>") {
		t.Fatalf("library dashboard must filter books by metadata, got: %s", rec.Body.String())
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/docs/_search?q=alpha", nil)
	req.Header.Set("HX-Request", "true")
	ls.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected library search 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "/docs/alpha/guides/first?q=alpha") {
		t.Fatalf("expected alpha result in body, got: %s", body)
	}
	if !strings.Contains(body, "/docs/beta/guides/second?q=alpha") {
		t.Fatalf("expected beta result in body, got: %s", body)
	}
	if strings.Contains(body, `hx-target="#page-content"`) {
		t.Fatalf("expected library search results to use plain links, got: %s", body)
	}
}

func TestLibraryRejectsDuplicateBookSlugs(t *testing.T) {
	books := []*library.Book{
		{Slug: "docs", ContentDir: "/repos/security/docs"},
		{Slug: "docs", ContentDir: "/repos/admin/docs"},
	}

	_, err := NewLibrary(LibraryConfig{}, nil, books, nil)
	if err == nil {
		t.Fatal("expected duplicate library slug to fail")
	}
	for _, expected := range []string{"duplicate library slug \"docs\"", "/repos/security/docs", "/repos/admin/docs", "dyno.yaml"} {
		if !strings.Contains(err.Error(), expected) {
			t.Fatalf("expected error to contain %q, got: %v", expected, err)
		}
	}
}

func TestLibraryBookPageKeepsSiteHomeAndDashboardLinks(t *testing.T) {
	rootA := t.TempDir()
	contentA := filepath.Join(rootA, "wiki-a")

	writeTestFile(t, filepath.Join(contentA, "index.md"), "# Alpha\n\nHome.\n")
	writeTestFile(t, filepath.Join(contentA, "guides", "first.md"), "# First\n\nBody.\n")
	writeTestFile(t, filepath.Join(contentA, "dyno.yaml"), "title: Alpha Docs\nlogo_text: Alpha\nslug: alpha\nbase_path: /docs\n")

	renderer, err := markdown.NewRenderer()
	if err != nil {
		t.Fatal(err)
	}
	plainText := func(src string) (string, error) {
		return renderer.ToPlainText([]byte(src))
	}
	bookA, err := library.Load(contentA, "/docs", plainText, nil)
	if err != nil {
		t.Fatal(err)
	}

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	staticFS := os.DirFS(repoRoot)
	ls, err := NewLibrary(LibraryConfig{
		Title:    "Library",
		LogoText: "Dyno",
		BasePath: "/docs",
		DevMode:  true,
	}, staticFS, []*library.Book{bookA}, renderer)
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/docs/alpha/guides/first", nil)
	ls.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected book page 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `href="/docs/alpha/"`) {
		t.Fatalf("expected logo to point to book home, got: %s", body)
	}
	if !strings.Contains(body, `href="/docs/"`) || !strings.Contains(body, `Library`) {
		t.Fatalf("expected dashboard link, got: %s", body)
	}
}

func TestAgentsDocumentGetsVisualMarkers(t *testing.T) {
	siteRoot := t.TempDir()
	contentDir := filepath.Join(siteRoot, "wiki")
	writeTestFile(t, filepath.Join(contentDir, "AGENTS.md"), "# Agents\n\nInstructions.\n")

	cfg := &config.SiteConfig{Title: "Wiki Docs"}
	basePath := ""
	cfg.BasePath = &basePath
	cfg.Defaults()

	nav, err := navigation.BuildTree(contentDir, cfg.GetBasePath())
	if err != nil {
		t.Fatal(err)
	}
	renderer, err := markdown.NewRenderer()
	if err != nil {
		t.Fatal(err)
	}
	idx, err := search.BuildIndex(nav, func(src string) (string, error) {
		return renderer.ToPlainText([]byte(src))
	})
	if err != nil {
		t.Fatal(err)
	}

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	staticFS := os.DirFS(repoRoot)
	srv, err := New(Config{
		SiteRoot:   siteRoot,
		ContentDir: contentDir,
		DevMode:    true,
		SiteCfg:    cfg,
	}, staticFS, nav, idx, renderer)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/agents", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "nav-badge-agent") {
		t.Fatalf("expected nav AGENT badge, got: %s", body)
	}
	if !strings.Contains(body, "Agent instructions") {
		t.Fatalf("expected page AGENT marker, got: %s", body)
	}
}

func TestTasksBlocksAndTaskListsRender(t *testing.T) {
	siteRoot := t.TempDir()
	contentDir := filepath.Join(siteRoot, "wiki")

	writeTestFile(t, filepath.Join(contentDir, "index.md"), "# Home\n\nWelcome.\n")
	writeTestFile(t, filepath.Join(contentDir, "planning", "roadmap.md"), "# Roadmap\n\n- [x] Done task with `code`.\n- [ ] Open task with `SAP BW`, `ABS`, `tSM` and `41021 -> 41026/41027/41177/41221` inline code.\n")
	writeTestFile(t, filepath.Join(contentDir, "planning", "dashboard.md"), "# Dashboard\n\n- [x] Closed dashboard task.\n- [ ] Keep dashboard task open.\n- [ ] Second dashboard task open.\n\n```tasks\nnot done\npath includes planning/dashboard\nsort by description\n```\n")
	writeTestFile(t, filepath.Join(contentDir, "planning", "overview.md"), "# Tasks Overview\n\n```tasks\npath includes planning\nsort by description\n```\n")

	cfg := &config.SiteConfig{Title: "Wiki Docs"}
	basePath := ""
	cfg.BasePath = &basePath
	cfg.Defaults()

	nav, err := navigation.BuildTree(contentDir, cfg.GetBasePath())
	if err != nil {
		t.Fatal(err)
	}
	renderer, err := markdown.NewRenderer()
	if err != nil {
		t.Fatal(err)
	}
	idx, err := search.BuildIndex(nav, func(src string) (string, error) {
		return renderer.ToPlainText([]byte(src))
	})
	if err != nil {
		t.Fatal(err)
	}

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	staticFS := os.DirFS(repoRoot)
	srv, err := New(Config{
		SiteRoot:   siteRoot,
		ContentDir: contentDir,
		DevMode:    true,
		SiteCfg:    cfg,
	}, staticFS, nav, idx, renderer)
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/planning/roadmap", nil)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected roadmap 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `class="task-list-item"`) {
		t.Fatalf("expected GFM task list markup, got: %s", body)
	}
	if strings.Contains(body, `class="tasks-view"`) {
		t.Fatalf("expected roadmap page to render plain checklist only, got: %s", body)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/planning/dashboard", nil)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected dashboard 200, got %d", rec.Code)
	}
	body = rec.Body.String()
	if !strings.Contains(body, `class="tasks-view"`) {
		t.Fatalf("expected tasks view wrapper, got: %s", body)
	}
	if !strings.Contains(body, `id="tasks-0"`) {
		t.Fatalf("expected task anchor, got: %s", body)
	}
	if !strings.Contains(body, `id="tasks-0-filter"`) {
		t.Fatalf("expected task filter anchor, got: %s", body)
	}
	if !strings.Contains(body, `href="/planning/dashboard#tasks-0-filter"`) {
		t.Fatalf("expected page badge to point at task filter, got: %s", body)
	}
	if !strings.Contains(body, "All tasks") {
		t.Fatalf("expected global tasks link label, got: %s", body)
	}
	if !strings.Contains(body, `class="tasks-row tasks-row-open"`) {
		t.Fatalf("expected table-like task rows, got: %s", body)
	}
	if !strings.Contains(body, `class="tasks-page-badge"`) {
		t.Fatalf("expected page-level task badge, got: %s", body)
	}
	if !strings.Contains(body, `2 open`) || !strings.Contains(body, `0 done`) {
		t.Fatalf("expected filtered open task counts, got: %s", body)
	}
	if !strings.Contains(body, `class="tasks-row-index">1</span>`) || !strings.Contains(body, `class="tasks-row-index">2</span>`) {
		t.Fatalf("expected local task numbering, got: %s", body)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/_tasks", nil)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected task summary 200, got %d", rec.Code)
	}
	body = rec.Body.String()
	if !strings.Contains(body, "Task list summary") {
		t.Fatalf("expected task summary title, got: %s", body)
	}
	if !strings.Contains(body, `class="tasks-summary-chip"`) {
		t.Fatalf("expected summary page chips, got: %s", body)
	}
	if !strings.Contains(body, `href="#tasks-page-`) {
		t.Fatalf("expected summary page anchors, got: %s", body)
	}
	if !strings.Contains(body, `href="/planning/dashboard#tasks-0"`) {
		t.Fatalf("expected anchor link back to dashboard task block, got: %s", body)
	}
}
