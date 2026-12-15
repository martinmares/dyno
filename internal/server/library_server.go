package server

import (
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/mares/dyno/internal/comments"
	"github.com/mares/dyno/internal/library"
	"github.com/mares/dyno/internal/markdown"
	"github.com/mares/dyno/internal/metadata"
	"github.com/mares/dyno/internal/search"
)

// LibraryServer serves a collection of books (multiple --site flags).
type LibraryServer struct {
	title    string
	logoText string
	subtitle string
	basePath string
	books    []*library.Book
	servers  map[string]*Server // slug → per-book Server
	tmplFS   fs.FS
	devMode  bool
	tmpl     *template.Template
	mux      *http.ServeMux
	metrics  *metrics
	metadata *metadata.Index
}

// LibraryConfig holds top-level configuration for library mode.
type LibraryConfig struct {
	Title              string // used in <title> (e.g. "Dyno Docs")
	LogoText           string // short name in navbar (e.g. "Dyno")
	Subtitle           string
	BasePath           string
	DevMode            bool
	Version            string
	Commit             string
	BuildTime          time.Time
	Comments           comments.Store
	CommentsManagement string
}

// NewLibrary creates a LibraryServer that routes across all books.
func NewLibrary(cfg LibraryConfig, staticFS fs.FS, books []*library.Book, renderer *markdown.Renderer) (*LibraryServer, error) {
	if err := validateLibraryBookSlugs(books); err != nil {
		return nil, err
	}

	tmplFS, err := fs.Sub(staticFS, "templates")
	if err != nil {
		return nil, err
	}

	assetsFS, err := fs.Sub(staticFS, "assets")
	if err != nil {
		return nil, err
	}

	ls := &LibraryServer{
		title:    cfg.Title,
		logoText: cfg.LogoText,
		subtitle: cfg.Subtitle,
		basePath: cfg.BasePath,
		books:    books,
		servers:  make(map[string]*Server),
		tmplFS:   tmplFS,
		devMode:  cfg.DevMode,
		mux:      http.NewServeMux(),
		metrics:  newMetrics(),
	}
	metadataIndices := make([]*metadata.Index, 0, len(books))
	for _, book := range books {
		metadataIndices = append(metadataIndices, book.Metadata)
	}
	ls.metadata = metadata.Merge(metadataIndices...)

	if !cfg.DevMode {
		tmpl, err := parseTemplates(tmplFS)
		if err != nil {
			return nil, err
		}
		ls.tmpl = tmpl
	}

	// Assets served at /assets/
	ls.mux.Handle("GET /assets/", http.StripPrefix("/assets/", http.FileServer(http.FS(assetsFS))))

	// Dashboard
	base := cfg.BasePath
	searchPath := "/_search"
	if base != "" {
		searchPath = base + "/_search"
	}
	if base == "" {
		ls.mux.HandleFunc("GET /{$}", ls.dashboardHandler)
	} else {
		ls.mux.HandleFunc("GET /", ls.rootRedirectHandler)
		ls.mux.HandleFunc("GET "+base+"/{$}", ls.dashboardHandler)
		ls.mux.HandleFunc("GET "+base, ls.dashboardHandler)
	}

	ls.mux.HandleFunc("GET /_search", ls.searchHandler)
	if searchPath != "/_search" {
		ls.mux.HandleFunc("GET "+searchPath, ls.searchHandler)
	}
	ls.mux.HandleFunc("GET /health", ls.healthHandler)
	ls.mux.HandleFunc("GET /healthz", ls.healthHandler)
	ls.mux.HandleFunc("GET /livez", ls.healthHandler)
	ls.mux.HandleFunc("GET /readyz", ls.healthHandler)
	ls.mux.Handle("GET /metrics", ls.metrics.handler())
	ls.mux.HandleFunc("POST /api-proxy", ls.apiProxyHandlerShared())

	// Per-book sub-servers: register all their routes under basePath/slug/
	for _, book := range books {
		bookBasePath := strings.TrimRight(base, "/") + "/" + book.Slug
		dashboardURL := base + "/"
		if base == "" {
			dashboardURL = "/"
		}
		bookCfg := Config{
			SiteRoot:           book.SiteRoot,
			ContentDir:         book.ContentDir,
			Port:               "",
			DevMode:            cfg.DevMode,
			SiteCfg:            book.Cfg,
			Version:            cfg.Version,
			Commit:             cfg.Commit,
			BuildTime:          cfg.BuildTime,
			LibraryURL:         dashboardURL,
			Comments:           cfg.Comments,
			CommentsManagement: cfg.CommentsManagement,
		}
		// Override the book's base_path to bookBasePath so nav links are correct.
		bookCfg.SiteCfg = cloneCfgWithBasePath(book.Cfg, bookBasePath)

		srv, err := newBookServer(bookCfg, staticFS, book, renderer)
		if err != nil {
			return nil, fmt.Errorf("book %q: %w", book.Slug, err)
		}
		ls.servers[book.Slug] = srv

		// Route all requests under basePath/slug/ to this book's mux.
		pattern := "GET " + bookBasePath + "/{path...}"
		slug := book.Slug
		ls.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			ls.servers[slug].mux.ServeHTTP(w, r)
		})
		if cfg.Comments != nil {
			postPattern := "POST " + bookBasePath + "/_comments"
			ls.mux.HandleFunc(postPattern, func(w http.ResponseWriter, r *http.Request) {
				ls.servers[slug].mux.ServeHTTP(w, r)
			})
			ls.mux.HandleFunc("PATCH "+bookBasePath+"/_comments/{id}", func(w http.ResponseWriter, r *http.Request) {
				ls.servers[slug].mux.ServeHTTP(w, r)
			})
		}
		slog.Info("registered book", "slug", book.Slug, "path", bookBasePath, "pages", book.PageCount)
	}

	return ls, nil
}

func validateLibraryBookSlugs(books []*library.Book) error {
	seen := make(map[string]*library.Book, len(books))
	for _, book := range books {
		if previous, ok := seen[book.Slug]; ok {
			return fmt.Errorf(
				"duplicate library slug %q for sites %q and %q; set a unique 'slug' in each site's dyno.yaml or in its dyno-library.yaml entry",
				book.Slug, previous.ContentDir, book.ContentDir,
			)
		}
		seen[book.Slug] = book
	}
	return nil
}

// ReloadBook swaps the nav/search index for a single book atomically (used by git auto-pull).
func (ls *LibraryServer) ReloadBook(book *library.Book) {
	srv, ok := ls.servers[book.Slug]
	if !ok {
		slog.Warn("git reload: unknown book slug", "slug", book.Slug)
		return
	}
	srv.Reload(book.Nav, book.Idx)
	for i, current := range ls.books {
		if current.Slug == book.Slug {
			ls.books[i] = book
			break
		}
	}
	indices := make([]*metadata.Index, 0, len(ls.books))
	for _, current := range ls.books {
		indices = append(indices, current.Metadata)
	}
	ls.metadata = metadata.Merge(indices...)
}

// Handler returns the HTTP handler with middleware applied.
func (ls *LibraryServer) Handler() http.Handler {
	cache := cacheMiddleware
	if ls.devMode {
		cache = devCacheMiddleware
	}
	return recoveryMiddleware(loggingMiddleware(metricsMiddleware(ls.metrics, gzipMiddleware(cache(ls.mux)))))
}

func (ls *LibraryServer) rootRedirectHandler(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, ls.basePath+"/", http.StatusMovedPermanently)
}

func (ls *LibraryServer) healthHandler(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("OK"))
}

func (ls *LibraryServer) getTemplate() (*template.Template, error) {
	if !ls.devMode {
		return ls.tmpl, nil
	}
	return parseTemplates(ls.tmplFS)
}

// bookCardData is passed to the library.html template for each book card.
type bookCardData struct {
	Title       string
	Description string
	Icon        string
	AccentColor string
	BookPath    string
	PageCount   int
	WordCount   int
	CardLabel   string
	CardLinks   []cardLinkEntry
}

type cardLinkEntry struct {
	Title string
	Href  string
}

func libraryCardHref(basePath, configuredPath string) string {
	if strings.HasPrefix(configuredPath, "http://") || strings.HasPrefix(configuredPath, "https://") {
		return configuredPath
	}
	return strings.TrimRight(basePath, "/") + "/" + strings.TrimLeft(configuredPath, "/")
}

func (ls *LibraryServer) dashboardHandler(w http.ResponseWriter, r *http.Request) {
	tmpl, err := ls.getTemplate()
	if err != nil {
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}

	filter := ls.metadata.Parse(r.URL.Query())
	filterQuery := metadata.Encode(filter)
	allowed := ls.metadata.Allowed(filter)
	cards := make([]bookCardData, 0, len(ls.books))
	for _, book := range ls.books {
		color := book.Cfg.Color
		if color == "" {
			color = "#066fd1"
		}
		bookPath := strings.TrimRight(ls.basePath, "/") + "/" + book.Slug
		pageCount := book.PageCount
		if allowed != nil {
			pageCount = 0
			for pagePath := range allowed {
				if strings.HasPrefix(pagePath, bookPath+"/") || pagePath == bookPath {
					pageCount++
				}
			}
			if pageCount == 0 {
				continue
			}
		}
		label := book.Cfg.Card.Label
		if label == "" {
			label = "Pages"
		}
		var cardLinks []cardLinkEntry
		if len(book.Cfg.Card.Links) > 0 {
			for _, link := range book.Cfg.Card.Links {
				if strings.TrimSpace(link.Title) == "" || strings.TrimSpace(link.Path) == "" {
					continue
				}
				cardLinks = append(cardLinks, cardLinkEntry{Title: link.Title, Href: libraryCardHref(ls.basePath, link.Path)})
			}
		} else {
			for _, page := range book.PreviewPages(8) {
				cardLinks = append(cardLinks, cardLinkEntry{Title: page.Title, Href: page.FullPath})
			}
		}
		cards = append(cards, bookCardData{
			Title:       book.Cfg.Title,
			Description: book.Cfg.Description,
			Icon:        book.Cfg.Icon,
			AccentColor: color,
			BookPath:    bookPath + filterQuery,
			PageCount:   pageCount,
			WordCount:   book.WordCount,
			CardLabel:   label,
			CardLinks:   cardLinks,
		})
	}

	// Reuse asset URLs from any book server.
	appJSURL, appCSSURL := "/assets/app.js", "/assets/app.css"
	bulmaCSSURL, htmxURL, mermaidURL := "/assets/bulma.min.css", "/assets/htmx.min.js", "/assets/mermaid.min.js"
	for _, srv := range ls.servers {
		appJSURL = srv.assetURL("app.js")
		appCSSURL = srv.assetURL("app.css")
		bulmaCSSURL = srv.assetURL("bulma.min.css")
		htmxURL = srv.assetURL("htmx.min.js")
		mermaidURL = srv.assetURL("mermaid.min.js")
		break
	}

	data := LibraryData{
		PinsSources: ls.pinSources(),
		Title:       ls.title,
		LogoText:    ls.logoText,
		Subtitle:    ls.subtitle,
		Books:       cards,
		BasePath:    ls.basePath,
		SearchURL:   strings.TrimRight(ls.basePath, "/") + "/_search" + filterQuery,
		AppJSURL:    appJSURL,
		AppCSSURL:   appCSSURL,
		BulmaCSSURL: bulmaCSSURL,
		HTMXURL:     htmxURL,
		MermaidURL:  mermaidURL,
		IsHTMX:      r.Header.Get("HX-Request") == "true",
		// The library dashboard is an orientation page, not a faceted search
		// form. Book-level catalogues can opt into focused metadata filters.
		MetadataFacets: nil,
		FilterQuery:    filterQuery,
		FiltersActive:  len(filter) > 0,
	}

	if err := tmpl.ExecuteTemplate(w, "library-base.html", data); err != nil {
		slog.Error("library template error", "err", err)
	}
}

func (ls *LibraryServer) searchHandler(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	filter := ls.metadata.Parse(r.URL.Query())
	allowed := ls.metadata.Allowed(filter)
	resultValues := r.URL.Query()
	resultValues.Set("q", q)
	resultValues.Del("page")
	var results []search.SearchResult
	offset := searchOffset(r)
	total := 0
	if q != "" {
		for _, book := range ls.books {
			hits, count := book.Idx.SearchPage(q, allowed, 0, offset+searchPageSize)
			total += count
			for _, res := range hits {
				res.BookTitle = book.Cfg.Title
				res.BookSlug = book.Slug
				results = append(results, res)
			}
		}
		// Re-sort merged results by score descending
		sortResults(results)
		end := min(len(results), offset+searchPageSize)
		results = results[min(offset, end):end]
	}

	// Build asset URLs
	appJSURL := "/assets/app.js"
	appCSSURL := "/assets/app.css"
	bulmaCSSURL := "/assets/bulma.min.css"
	for _, srv := range ls.servers {
		appJSURL = srv.assetURL("app.js")
		appCSSURL = srv.assetURL("app.css")
		bulmaCSSURL = srv.assetURL("bulma.min.css")
		break
	}

	data := SearchData{
		PinsSources: ls.pinSources(),
		Query:       q,
		Results:     results,
		IsHTMX:      r.Header.Get("HX-Request") == "true",
		Title:       "Search",
		BasePath:    ls.basePath,
		SearchURL:   strings.TrimRight(ls.basePath, "/") + "/_search" + metadata.Encode(filter),
		AppJSURL:    appJSURL,
		AppCSSURL:   appCSSURL,
		BulmaCSSURL: bulmaCSSURL,
		FilterQuery: metadata.Encode(filter),
		ResultQuery: "?" + resultValues.Encode(),
	}
	setSearchPagination(&data, r, total, offset)

	tmpl, err := ls.getTemplate()
	if err != nil {
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}

	if data.IsHTMX {
		if err := tmpl.ExecuteTemplate(w, "search-results", data); err != nil {
			slog.Error("search template error", "err", err)
		}
		return
	}
	if err := tmpl.ExecuteTemplate(w, "search-page.html", data); err != nil {
		slog.Error("search template error", "err", err)
	}
}

func sortResults(results []search.SearchResult) {
	sort.SliceStable(results, func(i, j int) bool { return searchResultBefore(results[i], results[j]) })
}

func searchResultBefore(a, b search.SearchResult) bool {
	if a.Partial != b.Partial {
		return !a.Partial
	}
	if a.Approximate != b.Approximate {
		return !a.Approximate
	}
	if a.Score == b.Score {
		return a.Path < b.Path
	}
	return a.Score > b.Score
}

// apiProxyHandlerShared returns a handler that delegates to the first book server's proxy.
func (ls *LibraryServer) apiProxyHandlerShared() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		for _, srv := range ls.servers {
			srv.apiProxyHandler(w, r)
			return
		}
		http.Error(w, "no books configured", http.StatusServiceUnavailable)
	}
}
