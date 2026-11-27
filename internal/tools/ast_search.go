package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"lostra/internal/files"
	"lostra/internal/hashline"
)

// ASTSearchTool performs structural AST search across Go source files using
// Go's native parser (and delegates pattern queries to `sg` / `ast-grep` when installed).
type ASTSearchTool struct{}

func (t *ASTSearchTool) Name() string   { return "ast_search" }
func (t *ASTSearchTool) ReadOnly() bool { return true }
func (t *ASTSearchTool) Description() string {
	return "Search structural AST declarations/calls (func, method, struct, interface, type, call, pattern)."
}
func (t *ASTSearchTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"kind":  map[string]any{"type": "string", "description": "Node kind: func, method, struct, interface, type, call, or pattern"},
			"query": map[string]any{"type": "string", "description": "Identifier substring or ast-grep pattern"},
			"path":  map[string]any{"type": "string", "description": "Optional relative path filter"},
			"lang":  map[string]any{"type": "string", "description": "Optional language hint"},
		},
		"required": []string{"query"},
	}
}

func (t *ASTSearchTool) Execute(ctx context.Context, ec ExecContext, args map[string]any) (Result, error) {
	kind := strings.ToLower(strings.TrimSpace(argString(args, "kind")))
	query := strings.TrimSpace(argString(args, "query"))
	subPath := strings.TrimSpace(argString(args, "path"))
	lang := strings.TrimSpace(argString(args, "lang"))
	if query == "" {
		return Result{OK: false, Summary: "ast_search: missing query", Output: "query argument is required"}, nil
	}

	targetRel := "."
	if subPath != "" {
		_, rel, inWS, err := ResolveWorkspacePath(ec.WorkspaceRoot, subPath)
		if err != nil || !inWS {
			return Result{OK: false, Summary: "ast_search: invalid path", Output: "path escapes workspace"}, nil
		}
		targetRel = rel
	}

	if kind == "pattern" {
		if sgBin, err := exec.LookPath("sg"); err == nil {
			return runAstGrep(ctx, sgBin, ec.WorkspaceRoot, query, targetRel, lang)
		}
	}

	return runGoASTSearch(ctx, ec.WorkspaceRoot, kind, query, targetRel)
}

func runAstGrep(ctx context.Context, sgBin, root, pattern, targetRel, lang string) (Result, error) {
	cmdArgs := []string{"run", "--pattern", pattern, "--json"}
	if lang != "" {
		cmdArgs = append(cmdArgs, "--lang", lang)
	}
	cmdArgs = append(cmdArgs, targetRel)
	cmdCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, sgBin, cmdArgs...)
	cmd.Dir = root
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return Result{OK: false, Summary: "ast_search cancelled", Output: ctx.Err().Error()}, ctx.Err()
		}
		return Result{OK: false, Summary: "ast_search (sg) failed", Output: strings.TrimSpace(errBuf.String() + "\n" + err.Error())}, nil
	}
	const maxASTOut = 32 * 1024
	output := out.String()
	truncated := false
	if len(output) > maxASTOut {
		output = output[:maxASTOut] + "\n...[truncated at 32 KiB]"
		truncated = true
	}
	var rawMatches []map[string]any
	if err := json.Unmarshal(out.Bytes(), &rawMatches); err != nil {
		return Result{OK: true, Summary: "ast_search (sg)", Output: output, Truncated: truncated}, nil
	}
	return Result{
		OK:        true,
		Summary:   fmt.Sprintf("ast_search %q (%d matches)", pattern, len(rawMatches)),
		Output:    output,
		Truncated: truncated,
	}, nil
}

func runGoASTSearch(ctx context.Context, root, kind, query, targetRel string) (Result, error) {
	idx, err := files.NewIndexer(root)
	if err != nil {
		return Result{OK: false, Summary: "ast_search failed", Output: err.Error()}, nil
	}

	fset := token.NewFileSet()
	lowerQ := strings.ToLower(query)
	var snippets []string
	matchCount := 0

	for _, rel := range idx.Paths() {
		if ctx != nil && ctx.Err() != nil {
			return Result{OK: false, Summary: "ast_search cancelled", Output: ctx.Err().Error()}, ctx.Err()
		}
		if matchCount >= 50 {
			break
		}
		if !strings.HasSuffix(rel, ".go") {
			continue
		}
		if targetRel != "." && rel != targetRel && !strings.HasPrefix(rel, targetRel+"/") {
			continue
		}

		fullPath := filepath.Join(root, rel)
		srcBytes, err := os.ReadFile(fullPath)
		if err != nil {
			continue
		}
		fileAST, err := parser.ParseFile(fset, fullPath, srcBytes, 0)
		if err != nil {
			continue
		}
		lines := strings.Split(strings.ReplaceAll(string(srcBytes), "\r\n", "\n"), "\n")

		ast.Inspect(fileAST, func(n ast.Node) bool {
			if n == nil || matchCount >= 50 {
				return false
			}
			nodeKind, nodeName, pos, end, ok := matchGoASTNode(n, kind, lowerQ)
			if !ok {
				return true
			}
			startLine := fset.Position(pos).Line
			endLine := fset.Position(end).Line
			if startLine < 1 {
				startLine = 1
			}
			previewEnd := min(len(lines), min(endLine, startLine+4))
			anchored := hashline.FormatRange(lines[startLine-1:previewEnd], startLine)
			snippets = append(snippets, fmt.Sprintf("%s:%d-%d [%s %s]\n%s",
				rel, startLine, endLine, nodeKind, nodeName, anchored))
			matchCount++
			return true
		})
	}

	return Result{
		OK:        true,
		Summary:   fmt.Sprintf("ast_search %q (%d matches)", query, matchCount),
		Output:    strings.Join(snippets, "\n\n"),
		Truncated: matchCount >= 50,
	}, nil
}

func matchGoASTNode(n ast.Node, kind, lowerQ string) (nodeKind, nodeName string, pos, end token.Pos, ok bool) {
	switch node := n.(type) {
	case *ast.FuncDecl:
		isMethod := node.Recv != nil && len(node.Recv.List) > 0
		k := "func"
		if isMethod {
			k = "method"
		}
		if kind != "" && kind != k && !(kind == "func" && isMethod) {
			return "", "", 0, 0, false
		}
		if strings.Contains(strings.ToLower(node.Name.Name), lowerQ) {
			return k, node.Name.Name, node.Pos(), node.End(), true
		}

	case *ast.TypeSpec:
		k := "type"
		switch node.Type.(type) {
		case *ast.StructType:
			k = "struct"
		case *ast.InterfaceType:
			k = "interface"
		}
		if kind != "" && kind != "type" && kind != k {
			return "", "", 0, 0, false
		}
		if strings.Contains(strings.ToLower(node.Name.Name), lowerQ) {
			return k, node.Name.Name, node.Pos(), node.End(), true
		}

	case *ast.CallExpr:
		if kind != "" && kind != "call" && kind != "pattern" {
			return "", "", 0, 0, false
		}
		name := exprName(node.Fun)
		if name != "" && strings.Contains(strings.ToLower(name), lowerQ) {
			return "call", name, node.Pos(), node.End(), true
		}
	}
	return "", "", 0, 0, false
}

func exprName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return exprName(e.X) + "." + e.Sel.Name
	default:
		return ""
	}
}
