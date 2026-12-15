package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"os"
	"sort"
	"strings"

	"github.com/mares/dyno/internal/comments"
	"github.com/mares/dyno/internal/frontmatter"
	"github.com/mares/dyno/internal/navigation"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/renderer/html"
)

var commentMarkdown = goldmark.New(
	goldmark.WithExtensions(extension.GFM),
	goldmark.WithRendererOptions(html.WithHardWraps()),
)

func (s *Server) listComments(documentID, pagePath string) ([]comments.Comment, error) {
	if s.comments == nil {
		return nil, nil
	}
	return s.comments.List(documentID, pagePath)
}

func (s *Server) commentDocumentID(pagePath string) string {
	node := navigation.FindNode(s.getNav(), pagePath)
	if node == nil || node.FSPath == "" {
		return ""
	}
	return s.commentDocumentIDFromFile(node.FSPath)
}

func (s *Server) commentDocumentIDFromFile(filename string) string {
	source, err := os.ReadFile(filename)
	if err != nil {
		return ""
	}
	values, err := frontmatter.Read(source)
	if err != nil {
		return ""
	}
	field := strings.TrimSpace(s.siteCfg.Comments.DocumentIDField)
	value, ok := values[field]
	if !ok {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(value))
}

func (s *Server) addCommentHandler(w http.ResponseWriter, r *http.Request) {
	if s.comments == nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseMultipartForm(1 << 20); err != nil && !errors.Is(err, http.ErrNotMultipart) {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}

	pagePath := strings.TrimSpace(r.FormValue("page_path"))
	if pagePath == "" {
		http.Error(w, "page_path is required", http.StatusBadRequest)
		return
	}
	if !s.isKnownPagePath(pagePath) {
		http.Error(w, "unknown page_path", http.StatusBadRequest)
		return
	}
	documentID := s.commentDocumentID(pagePath)
	if documentID == "" {
		http.Error(w, "page has no configured comment document id", http.StatusBadRequest)
		return
	}

	kind := strings.ToLower(strings.TrimSpace(r.FormValue("kind")))
	if kind == "" {
		kind = "comment"
	}
	body := strings.TrimSpace(r.FormValue("body"))
	if kind == "comment" && body == "" {
		http.Error(w, "body is required", http.StatusBadRequest)
		return
	}
	parentID := strings.TrimSpace(r.FormValue("parent_id"))
	if parentID != "" && !s.commentExists(documentID, pagePath, parentID) {
		http.Error(w, "unknown parent_id", http.StatusBadRequest)
		return
	}

	comment, err := s.comments.Add(comments.Comment{
		DocumentID: documentID,
		Kind:       kind,
		PagePath:   pagePath,
		ParentID:   parentID,
		Anchor:     strings.TrimSpace(r.FormValue("anchor")),
		Quote:      strings.TrimSpace(r.FormValue("quote")),
		Author:     s.commentAuthor(r),
		Body:       body,
	})
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, comments.ErrValidation) {
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}
	commentHTML, err := s.renderCommentHTML(comment)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	if wantsJSON(r) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(struct {
			comments.Comment
			BodyHTML    template.HTML `json:"body_html,omitempty"`
			CommentHTML template.HTML `json:"comment_html,omitempty"`
		}{Comment: comment, BodyHTML: renderCommentMarkdown(comment.Body), CommentHTML: commentHTML})
		return
	}
	http.Redirect(w, r, pagePath+"#comments", http.StatusSeeOther)
}

func (s *Server) updateCommentHandler(w http.ResponseWriter, r *http.Request) {
	item, documentID, pagePath, ok := s.managedComment(w, r)
	if !ok {
		return
	}
	if err := r.ParseMultipartForm(1 << 20); err != nil && !errors.Is(err, http.ErrNotMultipart) {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	if r.PostForm.Has("resolved") {
		value := r.PostForm.Get("resolved")
		if item.Kind == "highlight" || (value != "true" && value != "false") {
			http.Error(w, "invalid comment resolution", http.StatusBadRequest)
			return
		}
		item.Resolved = value == "true"
	} else if item.Kind == "highlight" {
		item.Quote = strings.TrimSpace(r.FormValue("quote"))
		item.Anchor = strings.TrimSpace(r.FormValue("anchor"))
	} else {
		item.Body = strings.TrimSpace(r.FormValue("body"))
		author := strings.TrimSpace(r.FormValue("author"))
		if author != "" {
			item.Author = author
		}
	}
	item.DocumentID, item.PagePath = documentID, pagePath
	updated, err := s.comments.Update(item)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	commentHTML, err := s.renderCommentHTML(updated)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		comments.Comment
		BodyHTML    template.HTML `json:"body_html,omitempty"`
		CommentHTML template.HTML `json:"comment_html,omitempty"`
	}{Comment: updated, BodyHTML: renderCommentMarkdown(updated.Body), CommentHTML: commentHTML})
}

func (s *Server) deleteCommentHandler(w http.ResponseWriter, r *http.Request) {
	item, documentID, pagePath, ok := s.managedComment(w, r)
	if !ok {
		return
	}
	if err := s.comments.Delete(documentID, pagePath, item.ID); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) managedComment(w http.ResponseWriter, r *http.Request) (comments.Comment, string, string, bool) {
	if s.comments == nil || s.commentsManagement == "disabled" {
		http.Error(w, "comment management is disabled", http.StatusForbidden)
		return comments.Comment{}, "", "", false
	}
	pagePath := strings.TrimSpace(r.URL.Query().Get("page_path"))
	documentID := s.commentDocumentID(pagePath)
	if documentID == "" {
		http.Error(w, "unknown comment document", http.StatusBadRequest)
		return comments.Comment{}, "", "", false
	}
	items, err := s.listComments(documentID, pagePath)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return comments.Comment{}, "", "", false
	}
	for _, item := range items {
		if item.ID != r.PathValue("id") {
			continue
		}
		if s.commentsManagement == "author" {
			actor := s.authenticatedCommentAuthor(r)
			if actor == "" || actor != item.Author {
				http.Error(w, "not allowed to manage this annotation", http.StatusForbidden)
				return comments.Comment{}, "", "", false
			}
		}
		return item, documentID, pagePath, true
	}
	http.NotFound(w, r)
	return comments.Comment{}, "", "", false
}

func (s *Server) authenticatedCommentAuthor(r *http.Request) string {
	for _, name := range []string{"X-Auth-Request-User", "X-Forwarded-User", "Remote-User"} {
		if value := strings.TrimSpace(r.Header.Get(name)); value != "" {
			return value
		}
	}
	return ""
}

func (s *Server) isKnownPagePath(pagePath string) bool {
	return navigation.FindNode(s.getNav(), pagePath) != nil
}

func (s *Server) commentExists(documentID, pagePath, id string) bool {
	existing, err := s.listComments(documentID, pagePath)
	if err != nil {
		return false
	}
	for _, comment := range existing {
		if comment.ID == id {
			return true
		}
	}
	return false
}

func (s *Server) commentAuthor(r *http.Request) string {
	if value := s.authenticatedCommentAuthor(r); value != "" {
		return value
	}
	return strings.TrimSpace(r.FormValue("author"))
}

func wantsJSON(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "application/json") ||
		strings.Contains(r.Header.Get("Content-Type"), "application/json")
}

func renderCommentMarkdown(src string) template.HTML {
	var buf bytes.Buffer
	if err := commentMarkdown.Convert([]byte(src), &buf); err != nil {
		return template.HTML(template.HTMLEscapeString(src))
	}
	return template.HTML(buf.String())
}

type commentFragmentData struct {
	Nodes       []CommentNode
	CommentsURL string
	CurrentPath string
	Management  string
}

func (s *Server) renderCommentHTML(comment comments.Comment) (template.HTML, error) {
	tmpl, err := s.getTemplate()
	if err != nil {
		return "", err
	}
	var buf bytes.Buffer
	data := commentFragmentData{
		Nodes:       []CommentNode{{Comment: comment, BodyHTML: renderCommentMarkdown(comment.Body)}},
		CommentsURL: s.commentsPath,
		CurrentPath: comment.PagePath,
		Management:  s.commentsManagement,
	}
	if err := tmpl.ExecuteTemplate(&buf, "comment-tree", data); err != nil {
		return "", err
	}
	return template.HTML(buf.String()), nil
}

func buildCommentTree(items []comments.Comment, render func(string) template.HTML) []CommentNode {
	children := make(map[string][]comments.Comment)
	known := make(map[string]bool, len(items))
	for _, item := range items {
		known[item.ID] = true
	}
	for _, item := range items {
		parentID := item.ParentID
		if parentID != "" && !known[parentID] {
			parentID = ""
		}
		children[parentID] = append(children[parentID], item)
	}
	for parentID := range children {
		sort.SliceStable(children[parentID], func(i, j int) bool {
			return children[parentID][i].CreatedAt.Before(children[parentID][j].CreatedAt)
		})
	}

	var walk func(parentID string, depth int) []CommentNode
	walk = func(parentID string, depth int) []CommentNode {
		items := children[parentID]
		nodes := make([]CommentNode, 0, len(items))
		for _, item := range items {
			nodes = append(nodes, CommentNode{
				Comment:  item,
				BodyHTML: render(item.Body),
				Children: walk(item.ID, depth+1),
				Depth:    depth,
			})
		}
		return nodes
	}
	return walk("", 0)
}
