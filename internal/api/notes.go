package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"net/http"
	"strings"

	"github.com/mvaldes14/nerv/internal/investigation"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/renderer"
	"github.com/yuin/goldmark/util"
)

type noteStore interface {
	CreateNote(context.Context, string, string) (investigation.Note, error)
	UpdateNote(context.Context, string, string, string) (investigation.Note, error)
	DeleteNote(context.Context, string, string) error
}

func (h *Handler) saveNote(w http.ResponseWriter, r *http.Request) {
	if h.notes == nil {
		writeError(w, http.StatusServiceUnavailable, "notes unavailable")
		return
	}
	// Allow JSON escaping overhead while bounding the request before decoding.
	r.Body = http.MaxBytesReader(w, r.Body, 8*investigation.MaxNoteBytes)
	defer r.Body.Close()
	var req struct {
		Markdown string `json:"markdown"`
	}
	if err := decodeStrictJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.Markdown) == "" || strings.ContainsRune(req.Markdown, 0) || len(req.Markdown) > investigation.MaxNoteBytes {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("markdown must be non-blank, contain no NUL bytes, and be at most %d bytes", investigation.MaxNoteBytes))
		return
	}

	var note investigation.Note
	var err error
	status := http.StatusCreated
	if noteID := r.PathValue("noteID"); noteID != "" {
		status = http.StatusOK
		note, err = h.notes.UpdateNote(r.Context(), r.PathValue("id"), noteID, req.Markdown)
	} else {
		note, err = h.notes.CreateNote(r.Context(), r.PathValue("id"), req.Markdown)
	}
	if err != nil {
		h.writeNoteError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, renderNote(note))
}

func (h *Handler) deleteNote(w http.ResponseWriter, r *http.Request) {
	if h.notes == nil {
		writeError(w, http.StatusServiceUnavailable, "notes unavailable")
		return
	}
	if err := h.notes.DeleteNote(r.Context(), r.PathValue("id"), r.PathValue("noteID")); err != nil {
		h.writeNoteError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) writeNoteError(w http.ResponseWriter, err error) {
	if errors.Is(err, investigation.ErrNoteNotFound) {
		writeError(w, http.StatusNotFound, "investigation or note not found")
		return
	}
	h.logger.Error("investigation note operation failed", "error", err)
	writeError(w, http.StatusInternalServerError, "investigation note operation failed")
}

type renderedNote struct {
	investigation.Note
	HTML string `json:"html"`
}

// The default renderer omits raw HTML. Use a stricter link policy and omit
// images so viewing a note never automatically fetches a note-authored URL.
var noteMarkdown = goldmark.New(goldmark.WithRendererOptions(
	renderer.WithNodeRenderers(util.Prioritized(noteLinkRenderer{}, 0)),
))

func renderNote(note investigation.Note) renderedNote {
	var out bytes.Buffer
	if err := noteMarkdown.Convert([]byte(note.Markdown), &out); err != nil {
		return renderedNote{Note: note, HTML: html.EscapeString(note.Markdown)}
	}
	return renderedNote{Note: note, HTML: out.String()}
}

type noteLinkRenderer struct{}

func (noteLinkRenderer) RegisterFuncs(reg renderer.NodeRendererFuncRegisterer) {
	reg.Register(ast.KindImage, func(w util.BufWriter, _ []byte, _ ast.Node, entering bool) (ast.WalkStatus, error) {
		if entering {
			_, _ = w.WriteString("[image omitted]")
		}
		return ast.WalkSkipChildren, nil
	})
	reg.Register(ast.KindLink, func(w util.BufWriter, _ []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
		dst := string(node.(*ast.Link).Destination)
		if safeNoteURL(dst) {
			if entering {
				_, _ = w.WriteString(`<a href="` + html.EscapeString(dst) + `">`)
			} else {
				_, _ = w.WriteString("</a>")
			}
		}
		return ast.WalkContinue, nil
	})
	reg.Register(ast.KindAutoLink, func(w util.BufWriter, source []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
		if entering {
			link := node.(*ast.AutoLink)
			dst := string(link.URL(source))
			if link.AutoLinkType == ast.AutoLinkEmail {
				dst = "mailto:" + dst
			}
			label := html.EscapeString(string(link.Label(source)))
			if safeNoteURL(dst) {
				label = `<a href="` + html.EscapeString(dst) + `">` + label + "</a>"
			}
			_, _ = w.WriteString(label)
		}
		return ast.WalkContinue, nil
	})
}

func safeNoteURL(dst string) bool {
	dst = strings.ToLower(dst)
	return strings.HasPrefix(dst, "https://") || strings.HasPrefix(dst, "http://") || strings.HasPrefix(dst, "mailto:")
}
