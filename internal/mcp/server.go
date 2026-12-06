//go:build fts5

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/pieteams/piekbs/internal/kb"
)

const serverInstructions = `PieKBS is this project's knowledge search engine. It stores distilled wiki
pages (source-notes, concepts, comparisons, decisions) and the raw documents
they cite. It returns MATERIALS, not answers: search iteratively, cross-verify,
and synthesize your own conclusion.

Use PieKBS when the user asks why or how something was designed, needs project
background or rationale that is not in the code, or prior art may exist. Do not
use it for questions answerable from current code or git history.

WORKFLOW
1. kb_search(query=...) with several different keyword sets. Never repeat the
   same query; switch keywords or topic angle.
2. kb_page(ids=[...]) to deep-read the best results (up to 5 IDs, or one ID
   with full=true for untruncated text).
3. kb_add(filename, content, source_url?) to store new knowledge.

QUERY FORMULATION
FTS matches exact terms, so rewrite casual questions into domain keywords and
add aliases, abbreviations, and cross-language variants:
  "why is it so expensive" → "pricing strategy cost analysis pricing factors"
  "how do I use this feature" → "feature guide configuration setup usage"
  "recall" → "recall", "Context Recall", "CR"

CITATION
Cite result id/path fields, e.g. "According to [wiki/source-notes/x.md], ...".
Acknowledge conflicts in results, and say so if context is insufficient.`

// Start creates an MCP HTTP server, registers KB tools, and listens on addr.
// If apiKey is non-empty, requests must include either:
//   - Authorization: Bearer <apiKey> (recommended, HTTP standard)
//   - x-api-key: <apiKey> (deprecated, will be removed in 6 months)
func Start(addr, kbRoot, apiKey string) error {
	mux := http.NewServeMux()
	RegisterRoutes(mux, kbRoot, apiKey)
	return http.ListenAndServe(addr, mux)
}

// ServeStdio runs an MCP stdio server for hosted agent environments (Hermes,
// OpenClaw, etc.). Blocks until stdin is closed or the process receives a signal.
func ServeStdio(kbRoot, apiKey string) error {
	s := mcpserver.NewMCPServer(
		"piekbs",
		"1.0.0",
		mcpserver.WithToolCapabilities(false),
		mcpserver.WithInstructions(serverInstructions),
	)
	registerTools(s, kbRoot, nil)
	return mcpserver.NewStdioServer(s).Listen(context.Background(), os.Stdin, os.Stdout)
}

// RegisterRoutes adds MCP endpoints to the given mux.
// Use this when sharing a mux with other handlers (e.g., Web UI).
func RegisterRoutes(mux *http.ServeMux, kbRoot string, apiKey ...string) {
	key := ""
	if len(apiKey) > 0 {
		key = apiKey[0]
	}
	s := mcpserver.NewMCPServer(
		"piekbs",
		"1.0.0",
		mcpserver.WithToolCapabilities(false),
		mcpserver.WithInstructions(serverInstructions),
	)

	registerTools(s, kbRoot, nil) // embedder always nil after devectorization

	httpSrv := mcpserver.NewStreamableHTTPServer(s)

	handler := withCORS(withAuth(key, withProtocolVersion(httpSrv)))
	mux.Handle("/mcp", handler)
	mux.Handle("/mcp/", handler)
}

// registerTools adds agent-facing KB tools to s.
// Admin tools (kb_status, kb_reindex, kb_lint) are intentionally excluded —
// use the Web UI or CLI instead: piekbs status / piekbs index / piekbs lint
func registerTools(s *mcpserver.MCPServer, kbRoot string, embedder kb.Embedder) {
	// kb_status, kb_reindex, kb_lint removed from MCP — available via Web UI and CLI.

	// kb_search ──────────────────────────────────────────────────────────────
	searchTool := mcp.NewTool("kb_search",
		mcp.WithDescription("Search the PieKBS knowledge base (FTS) and return ranked results."),
		mcp.WithString("query", mcp.Required(), mcp.Description("Search query (multiple keywords separated by spaces)")),
		mcp.WithString("layer", mcp.Description("Filter layer: wiki, raw, or schema")),
		mcp.WithString("kind", mcp.Description("Filter page kind: source-note, concept, comparison, decision")),
		mcp.WithNumber("limit", mcp.Description("Maximum source-notes (default 10); synthesized pages are capped at 3")),
	)
	s.AddTool(searchTool, func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		query := req.GetString("query", "")
		limit := req.GetInt("limit", 10)

		var layer *string
		if l := req.GetString("layer", ""); l != "" {
			layer = &l
		}
		var kind *string
		if k := req.GetString("kind", ""); k != "" {
			kind = &k
		}

		data := handleKBSearch(kbRoot, query, layer, kind, limit)
		return toolResultJSON(data)
	})

	// kb_context is superseded by kb_search + kb_page pattern.
	// Kept commented for reference. Remove after kb_page has been stable for 30 days.
	// contextTool := mcp.NewTool("kb_context",
	// 	mcp.WithDescription("Build a ready-to-use context bundle for a question: wiki pages, raw sources, graph neighbors, conflicts."),
	// 	mcp.WithString("question", mcp.Required(), mcp.Description("Question to build context for")),
	// 	mcp.WithNumber("limit", mcp.Description("Maximum wiki pages (default 10)")),
	// 	mcp.WithBoolean("no_vec", mcp.Description("Disable vector search (default false)")),
	// )
	// s.AddTool(contextTool, func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	// 	question := req.GetString("question", "")
	// 	limit := req.GetInt("limit", 10)
	// 	noVec := req.GetBool("no_vec", false)
	//
	// 	data := handleKBContext(kbRoot, question, limit, noVec, embedder)
	// 	return toolResultJSON(data)
	// })

	// kb_add ──────────────────────────────────────────────────────────────────
	addTool := mcp.NewTool("kb_add",
		mcp.WithDescription("Add a text document to the knowledge base. Writes content to raw/<filename> and triggers incremental indexing. Distillation runs asynchronously in the background."),
		mcp.WithString("filename", mcp.Required(), mcp.Description("Path relative to raw/, any subdirectory (e.g. 'references/article.md'). Use 'converted/' for agent-extracted PDF/Word/Excel/EPUB content.")),
		mcp.WithString("content", mcp.Required(), mcp.Description("File content (Markdown or plain text)")),
		mcp.WithString("source_url", mcp.Description("Original source URL, written as a comment at the top of the file")),
		mcp.WithBoolean("overwrite", mcp.Description("Overwrite if file already exists (default false)")),
	)
	s.AddTool(addTool, func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		filename := req.GetString("filename", "")
		content := req.GetString("content", "")
		sourceURL := req.GetString("source_url", "")
		overwrite := req.GetBool("overwrite", false)
		data := handleKBAdd(kbRoot, filename, content, sourceURL, overwrite)
		return toolResultJSON(data)
	})

	// kb_page ─────────────────────────────────────────────────────────────────
	pageTool := mcp.NewTool("kb_page",
		mcp.WithDescription("Fetch full content of one or more wiki pages by ID. Use after kb_search to deep-read results. Pass full=true with a single ID for untruncated text."),
		mcp.WithArray("ids", mcp.Required(), mcp.Description("Document IDs to fetch (1-5, from kb_search result id fields)")),
		mcp.WithBoolean("full", mcp.Description("Return complete untruncated text. Only applies when a single ID is passed (default false)")),
	)
	s.AddTool(pageTool, func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		ids := req.GetStringSlice("ids", nil)
		full := req.GetBool("full", false)
		data := handleKBPage(kbRoot, ids, full)
		return toolResultJSON(data)
	})

}

// toolResultJSON marshals data to JSON and returns a text CallToolResult.
func toolResultJSON(data map[string]interface{}) (*mcp.CallToolResult, error) {
	if errMsg, hasErr := data["error"]; hasErr {
		return mcp.NewToolResultError(fmt.Sprintf("%v", errMsg)), nil
	}
	b, err := json.Marshal(data)
	if err != nil {
		return nil, fmt.Errorf("marshal result: %w", err)
	}
	return mcp.NewToolResultText(string(b)), nil
}
