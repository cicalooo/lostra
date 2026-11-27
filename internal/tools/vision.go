package tools

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"lostra/internal/clipboard"
	"lostra/internal/llm"
)

const maxVisionImageBytes = 16 * 1024 * 1024

// ViewImageTool loads a local image file or the current system clipboard image
// as a multimodal ImageAttachment for vision-capable models.
type ViewImageTool struct{}

func (t *ViewImageTool) Name() string   { return "view_image" }
func (t *ViewImageTool) ReadOnly() bool { return true }
func (t *ViewImageTool) Description() string {
	return "Attach an image file (png/jpg/webp/gif/bmp) or 'clipboard' into multimodal vision context."
}
func (t *ViewImageTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{
				"type":        "string",
				"description": "Image path (workspace-relative, ~/..., absolute) or 'clipboard'",
			},
		},
		"required": []string{"path"},
	}
}

func (t *ViewImageTool) Execute(ctx context.Context, ec ExecContext, args map[string]any) (Result, error) {
	if !ec.Config.Vision.Enabled && len(ec.Config.Providers) > 0 {
		return Result{OK: false, Summary: "view_image disabled", Output: "vision is disabled in config"}, nil
	}
	rawPath := strings.TrimSpace(argString(args, "path"))
	if rawPath == "" {
		return Result{OK: false, Summary: "view_image: missing path", Output: "path argument is required"}, nil
	}

	if strings.EqualFold(rawPath, "clipboard") || strings.EqualFold(rawPath, "@clipboard") || strings.EqualFold(rawPath, "clip") {
		if !ec.Config.Vision.ClipboardEnabled && len(ec.Config.Providers) > 0 {
			return Result{OK: false, Summary: "clipboard vision disabled", Output: "vision.clipboard_enabled is false"}, nil
		}
		saveDir := filepath.Join(ec.WorkspaceRoot, ".lostra", "clipboard")
		if strings.TrimSpace(ec.WorkspaceRoot) == "" {
			saveDir = os.TempDir()
		}
		saved, mime, err := clipboard.ReadImageWithCodec(saveDir, ec.SessionCodec)
		if err != nil {
			return Result{OK: false, Summary: "view_image clipboard failed", Output: err.Error()}, nil
		}
		rawPath = saved
		_ = mime
	}

	expanded := expandTildePath(rawPath)
	absPath, relPath, inWS, err := ResolveWorkspacePath(ec.WorkspaceRoot, expanded)
	if err != nil {
		return Result{OK: false, Summary: "view_image: invalid path", Output: err.Error()}, nil
	}
	if ok, reason, pErr := checkPermission(ctx, ec, t.Name(), relPath, inWS); pErr != nil {
		return Result{OK: false, Summary: "view_image cancelled", Output: reason}, pErr
	} else if !ok {
		return Result{OK: false, Summary: "view_image denied: " + relPath, Output: reason}, nil
	}

	mime := ImageMIMEForExt(filepath.Ext(absPath))
	if mime == "" {
		return Result{
			OK:      false,
			Summary: "view_image: unsupported format",
			Output:  fmt.Sprintf("unsupported image extension for %q (supported: png, jpg, jpeg, webp, gif, bmp)", rawPath),
		}, nil
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return Result{OK: false, Summary: "view_image: stat failed", Output: err.Error()}, nil
	}
	if info.IsDir() {
		return Result{OK: false, Summary: "view_image: path is directory", Output: absPath + " is a directory"}, nil
	}
	if info.Size() > maxVisionImageBytes+1024 {
		return Result{OK: false, Summary: "view_image: too large", Output: fmt.Sprintf("image exceeds %d bytes", maxVisionImageBytes)}, nil
	}
	data, err := clipboard.ReadImageFile(absPath, ec.SessionCodec)
	if err != nil {
		return Result{OK: false, Summary: "view_image: read failed", Output: err.Error()}, nil
	}
	if len(data) > maxVisionImageBytes {
		return Result{OK: false, Summary: "view_image: too large", Output: fmt.Sprintf("image exceeds %d bytes", maxVisionImageBytes)}, nil
	}

	displayPath := relPath
	if !inWS {
		displayPath = absPath
	}
	att := llm.ImageAttachment{
		Path:       filepath.ToSlash(displayPath),
		MIMEType:   mime,
		Base64Data: base64.StdEncoding.EncodeToString(data),
	}
	return Result{
		OK:      true,
		Summary: fmt.Sprintf("Attached image %s (%s, %d bytes)", filepath.Base(absPath), mime, len(data)),
		Output:  fmt.Sprintf("Image attached for vision inspection: %s (%s, %d bytes)", att.Path, mime, len(data)),
		Images:  []llm.ImageAttachment{att},
	}, nil
}

// ImageMIMEForExt returns the image MIME type for supported image extensions.
func ImageMIMEForExt(ext string) string {
	switch strings.ToLower(strings.TrimSpace(ext)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	case ".bmp":
		return "image/bmp"
	default:
		return ""
	}
}

func expandTildePath(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}
