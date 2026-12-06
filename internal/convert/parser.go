//go:build fts5

package convert

import "strings"

// Parser defines the document parser interface.
// All parsers produce Markdown.
type Parser interface {
	// Extensions returns the file extensions supported by this parser (with leading dot, e.g. ".docx").
	Extensions() []string
	// Extract reads a file and returns Markdown content.
	Extract(path string) (string, error)
}

// Registry maps file extensions to parsers.
type Registry struct {
	parsers map[string]Parser
}

// NewRegistry creates a registry and registers all built-in parsers.
func NewRegistry() *Registry {
	r := &Registry{parsers: make(map[string]Parser)}
	r.Register(&DocxParser{})
	r.Register(&XlsxParser{})
	r.Register(&PptxParser{})
	r.Register(&PDFParser{})
	r.Register(&EpubParser{})
	r.Register(&HTMLParser{})
	r.Register(&CSVParser{})
	r.Register(&EmailParser{})
	return r
}

// Register adds a parser and maps all its extensions to it.
func (r *Registry) Register(p Parser) {
	for _, ext := range p.Extensions() {
		r.parsers[strings.ToLower(ext)] = p
	}
}

// Get returns the parser for a file extension.
func (r *Registry) Get(ext string) (Parser, bool) {
	p, ok := r.parsers[strings.ToLower(ext)]
	return p, ok
}

// Supports reports whether an extension has a registered parser.
func (r *Registry) Supports(ext string) bool {
	_, ok := r.Get(ext)
	return ok
}

// Extensions returns all registered extensions.
func (r *Registry) Extensions() []string {
	exts := make([]string, 0, len(r.parsers))
	for ext := range r.parsers {
		exts = append(exts, ext)
	}
	return exts
}
