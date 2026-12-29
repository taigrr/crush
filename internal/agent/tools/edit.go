package tools

import (
	"context"
	_ "embed"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/taigrr/crush/internal/checkpoint"
	"github.com/taigrr/crush/internal/diff"
	"github.com/taigrr/crush/internal/filepathext"
	"github.com/taigrr/crush/internal/filetracker"
	"github.com/taigrr/crush/internal/fsext"
	"github.com/taigrr/crush/internal/history"
	"github.com/taigrr/fantasy"

	"github.com/taigrr/crush/internal/lsp"
	"github.com/taigrr/crush/internal/permission"
)

type EditParams struct {
	FilePath   string `json:"file_path" description:"The absolute path to the file to modify"`
	OldString  string `json:"old_string" description:"The text to replace"`
	NewString  string `json:"new_string" description:"The text to replace it with"`
	ReplaceAll bool   `json:"replace_all,omitempty" description:"Replace all occurrences of old_string (default false)"`
	Regex      bool   `json:"regex,omitempty" description:"Treat old_string as a Go RE2 regex and new_string as its replacement template ($1, ${name}). Requires a unique match unless replace_all is set. No lookahead/lookbehind."`
	Verify     string `json:"verify,omitempty" description:"Optional shell command to run after a successful edit (e.g. 'go vet ./...' or 'tsc --noEmit'); its output is appended to the result. Same permission rules as the bash tool."`
}

type EditPermissionsParams struct {
	FilePath   string `json:"file_path"`
	OldContent string `json:"old_content,omitempty"`
	NewContent string `json:"new_content,omitempty"`
}

type EditResponseMetadata struct {
	Additions  int    `json:"additions"`
	Removals   int    `json:"removals"`
	OldContent string `json:"old_content,omitempty"`
	NewContent string `json:"new_content,omitempty"`
}

const EditToolName = "edit"

//go:embed edit.md
var editDescription string

type editContext struct {
	ctx         context.Context
	permissions permission.Service
	files       history.Service
	filetracker filetracker.Service
	workingDir  string
}

func NewEditTool(
	lspManager *lsp.Manager,
	permissions permission.Service,
	files history.Service,
	filetracker filetracker.Service,
	workingDir WorkingDirFunc,
) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		EditToolName,
		editDescription,
		func(ctx context.Context, params EditParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if params.FilePath == "" {
				return fantasy.NewTextErrorResponse("file_path is required"), nil
			}

			wd := workingDir(ctx)
			params.FilePath = filepathext.SmartJoin(wd, params.FilePath)

			var response fantasy.ToolResponse
			var err error

			editCtx := editContext{ctx, permissions, files, filetracker, wd}

			switch {
			case params.OldString == "":
				response, err = createNewFile(editCtx, params.FilePath, params.NewString, call)
			case params.Regex:
				response, err = replaceContentRegex(editCtx, params.FilePath, params.OldString, params.NewString, params.ReplaceAll, call)
			case params.NewString == "":
				response, err = deleteContent(editCtx, params.FilePath, params.OldString, params.ReplaceAll, call)
			default:
				response, err = replaceContent(editCtx, params.FilePath, params.OldString, params.NewString, params.ReplaceAll, call)
			}

			if err != nil {
				return response, err
			}
			if response.IsError {
				// Return early if there was an error during content replacement
				// This prevents unnecessary LSP diagnostics processing
				return response, nil
			}

			notifyLSPs(ctx, lspManager, params.FilePath)

			text := fmt.Sprintf("<result>\n%s\n</result>\n", response.Content)
			text += getDiagnostics(params.FilePath, lspManager)
			text += runVerify(ctx, permissions, wd, params.Verify, call.ID)
			response.Content = text
			return response, nil
		},
	)
}

func createNewFile(edit editContext, filePath, content string, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	fileInfo, err := os.Stat(filePath)
	if err == nil {
		if fileInfo.IsDir() {
			return fantasy.NewTextErrorResponse(fmt.Sprintf("path is a directory, not a file: %s", filePath)), nil
		}
		return fantasy.NewTextErrorResponse(fmt.Sprintf("file already exists: %s", filePath)), nil
	} else if !os.IsNotExist(err) {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("failed to access file: %s", err)), nil
	}

	dir := filepath.Dir(filePath)
	if err = os.MkdirAll(dir, 0o755); err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("failed to create parent directories: %s", err)), nil
	}

	sessionID := GetSessionFromContext(edit.ctx)
	if sessionID == "" {
		return fantasy.NewTextErrorResponse("session ID is required for creating a new file"), nil
	}

	_, additions, removals := diff.GenerateDiff(
		"",
		content,
		strings.TrimPrefix(filePath, edit.workingDir),
	)
	p, err := edit.permissions.Request(
		edit.ctx,
		permission.CreatePermissionRequest{
			SessionID:   sessionID,
			Path:        fsext.PathOrPrefix(filePath, edit.workingDir),
			ToolCallID:  call.ID,
			ToolName:    EditToolName,
			Action:      "write",
			Description: fmt.Sprintf("Create file %s", filePath),
			Params: EditPermissionsParams{
				FilePath:   filePath,
				OldContent: "",
				NewContent: content,
			},
		},
	)
	if err != nil {
		return fantasy.ToolResponse{}, err
	}
	if !p {
		resp := NewPermissionDeniedResponse()
		resp = fantasy.WithResponseMetadata(resp, EditResponseMetadata{
			OldContent: "",
			NewContent: content,
			Additions:  additions,
			Removals:   removals,
		})
		return resp, nil
	}

	err = checkpoint.WriteFile(filePath, []byte(content), 0o644)
	if err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("failed to write file: %s", err)), nil
	}

	// File can't be in the history so we create a new file history
	_, err = edit.files.Create(edit.ctx, sessionID, filePath, "")
	if err != nil {
		// Log error but don't fail the operation
		return fantasy.NewTextErrorResponse(fmt.Sprintf("file was written but recording its history failed: %s", err)), nil
	}

	// Add the new content to the file history
	_, err = edit.files.CreateVersion(edit.ctx, sessionID, filePath, content)
	if err != nil {
		// Log error but don't fail the operation
		slog.Error("Error creating file history version", "error", err)
	}

	edit.filetracker.RecordRead(edit.ctx, sessionID, filePath)

	notifyEditor(edit.ctx, filePath, "", content)

	return fantasy.WithResponseMetadata(
		fantasy.NewTextResponse("File created: "+filePath),
		EditResponseMetadata{
			OldContent: "",
			NewContent: content,
			Additions:  additions,
			Removals:   removals,
		},
	), nil
}

func deleteContent(edit editContext, filePath, oldString string, replaceAll bool, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	fileInfo, err := os.Stat(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return fantasy.NewTextErrorResponse(fmt.Sprintf("file not found: %s", filePath)), nil
		}
		return fantasy.NewTextErrorResponse(fmt.Sprintf("failed to access file: %s", err)), nil
	}

	if fileInfo.IsDir() {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("path is a directory, not a file: %s", filePath)), nil
	}

	sessionID := GetSessionFromContext(edit.ctx)
	if sessionID == "" {
		return fantasy.NewTextErrorResponse("session ID is required for deleting content"), nil
	}

	content, err := os.ReadFile(filePath)
	if err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("failed to read file: %s", err)), nil
	}

	oldContent, isCrlf := fsext.ToUnixLineEndings(string(content))

	previouslyRead := !edit.filetracker.LastReadTime(edit.ctx, sessionID, filePath).IsZero()
	newContent, regions, note, matchErr := applyEdit(oldContent, oldString, "", replaceAll)
	if matchErr != nil {
		return fantasy.NewTextErrorResponse(matchErr.Error()), nil
	}

	_, additions, removals := diff.GenerateDiff(
		oldContent,
		newContent,
		strings.TrimPrefix(filePath, edit.workingDir),
	)

	p, err := edit.permissions.Request(
		edit.ctx,
		permission.CreatePermissionRequest{
			SessionID:   sessionID,
			Path:        fsext.PathOrPrefix(filePath, edit.workingDir),
			ToolCallID:  call.ID,
			ToolName:    EditToolName,
			Action:      "write",
			Description: fmt.Sprintf("Delete content from file %s", filePath),
			Params: EditPermissionsParams{
				FilePath:   filePath,
				OldContent: oldContent,
				NewContent: newContent,
			},
		},
	)
	if err != nil {
		return fantasy.ToolResponse{}, err
	}
	if !p {
		resp := NewPermissionDeniedResponse()
		resp = fantasy.WithResponseMetadata(resp, EditResponseMetadata{
			OldContent: oldContent,
			NewContent: newContent,
			Additions:  additions,
			Removals:   removals,
		})
		return resp, nil
	}

	if isCrlf {
		newContent, _ = fsext.ToWindowsLineEndings(newContent)
	}

	err = checkpoint.WriteFileIfUnchanged(filePath, content, []byte(newContent), 0o644)
	if err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("failed to write file: %s", err)), nil
	}

	// Check if file exists in history
	file, err := edit.files.GetByPathAndSession(edit.ctx, filePath, sessionID)
	if err != nil {
		_, err = edit.files.Create(edit.ctx, sessionID, filePath, oldContent)
		if err != nil {
			// Log error but don't fail the operation
			return fantasy.NewTextErrorResponse(fmt.Sprintf("file was written but recording its history failed: %s", err)), nil
		}
	}
	if file.Content != oldContent {
		// User manually changed the content; store an intermediate version
		_, err = edit.files.CreateVersion(edit.ctx, sessionID, filePath, oldContent)
		if err != nil {
			slog.Error("Error creating file history version", "error", err)
		}
	}
	// Store the new version
	_, err = edit.files.CreateVersion(edit.ctx, sessionID, filePath, newContent)
	if err != nil {
		slog.Error("Error creating file history version", "error", err)
	}

	edit.filetracker.RecordRead(edit.ctx, sessionID, filePath)

	notifyEditor(edit.ctx, filePath, oldContent, newContent)

	return fantasy.WithResponseMetadata(
		fantasy.NewTextResponse(editSuccessText("Content deleted from file: "+filePath, newContent, snippetRegions(regions, previouslyRead, note), note)),
		EditResponseMetadata{
			OldContent: oldContent,
			NewContent: newContent,
			Additions:  additions,
			Removals:   removals,
		},
	), nil
}

func replaceContent(edit editContext, filePath, oldString, newString string, replaceAll bool, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	return replaceWith(edit, filePath, call, func(content string) (string, []lineRange, string, error) {
		return applyEdit(content, oldString, newString, replaceAll)
	})
}

func replaceContentRegex(edit editContext, filePath, pattern, replacement string, replaceAll bool, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	return replaceWith(edit, filePath, call, func(content string) (string, []lineRange, string, error) {
		newContent, spans, err := applyRegexEdit(content, pattern, replacement, replaceAll)
		if err != nil {
			return "", nil, "", err
		}
		return newContent, spanRegions(spans), fmt.Sprintf("Regex replaced %d match(es).", len(spans)), nil
	})
}

// replaceWith runs the shared read/permission/write/history pipeline for a
// content transformation produced by apply.
func replaceWith(edit editContext, filePath string, call fantasy.ToolCall, apply func(content string) (string, []lineRange, string, error)) (fantasy.ToolResponse, error) {
	fileInfo, err := os.Stat(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return fantasy.NewTextErrorResponse(fmt.Sprintf("file not found: %s", filePath)), nil
		}
		return fantasy.NewTextErrorResponse(fmt.Sprintf("failed to access file: %s", err)), nil
	}

	if fileInfo.IsDir() {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("path is a directory, not a file: %s", filePath)), nil
	}

	sessionID := GetSessionFromContext(edit.ctx)
	if sessionID == "" {
		return fantasy.NewTextErrorResponse("session ID is required for editing a file"), nil
	}

	content, err := os.ReadFile(filePath)
	if err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("failed to read file: %s", err)), nil
	}

	oldContent, isCrlf := fsext.ToUnixLineEndings(string(content))

	previouslyRead := !edit.filetracker.LastReadTime(edit.ctx, sessionID, filePath).IsZero()
	newContent, regions, note, matchErr := apply(oldContent)
	if matchErr != nil {
		return fantasy.NewTextErrorResponse(matchErr.Error()), nil
	}

	if oldContent == newContent {
		return fantasy.NewTextErrorResponse("new content is the same as old content. No changes made."), nil
	}
	_, additions, removals := diff.GenerateDiff(
		oldContent,
		newContent,
		strings.TrimPrefix(filePath, edit.workingDir),
	)

	p, err := edit.permissions.Request(
		edit.ctx,
		permission.CreatePermissionRequest{
			SessionID:   sessionID,
			Path:        fsext.PathOrPrefix(filePath, edit.workingDir),
			ToolCallID:  call.ID,
			ToolName:    EditToolName,
			Action:      "write",
			Description: fmt.Sprintf("Replace content in file %s", filePath),
			Params: EditPermissionsParams{
				FilePath:   filePath,
				OldContent: oldContent,
				NewContent: newContent,
			},
		},
	)
	if err != nil {
		return fantasy.ToolResponse{}, err
	}
	if !p {
		resp := NewPermissionDeniedResponse()
		resp = fantasy.WithResponseMetadata(resp, EditResponseMetadata{
			OldContent: oldContent,
			NewContent: newContent,
			Additions:  additions,
			Removals:   removals,
		})
		return resp, nil
	}

	if isCrlf {
		newContent, _ = fsext.ToWindowsLineEndings(newContent)
	}

	err = checkpoint.WriteFileIfUnchanged(filePath, content, []byte(newContent), 0o644)
	if err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("failed to write file: %s", err)), nil
	}

	// Check if file exists in history
	file, err := edit.files.GetByPathAndSession(edit.ctx, filePath, sessionID)
	if err != nil {
		_, err = edit.files.Create(edit.ctx, sessionID, filePath, oldContent)
		if err != nil {
			// Log error but don't fail the operation
			return fantasy.NewTextErrorResponse(fmt.Sprintf("file was written but recording its history failed: %s", err)), nil
		}
	}
	if file.Content != oldContent {
		// User manually changed the content; store an intermediate version
		_, err = edit.files.CreateVersion(edit.ctx, sessionID, filePath, oldContent)
		if err != nil {
			slog.Debug("Error creating file history version", "error", err)
		}
	}
	// Store the new version
	_, err = edit.files.CreateVersion(edit.ctx, sessionID, filePath, newContent)
	if err != nil {
		slog.Error("Error creating file history version", "error", err)
	}

	edit.filetracker.RecordRead(edit.ctx, sessionID, filePath)

	notifyEditor(edit.ctx, filePath, oldContent, newContent)

	return fantasy.WithResponseMetadata(
		fantasy.NewTextResponse(editSuccessText("Content replaced in file: "+filePath, newContent, snippetRegions(regions, previouslyRead, note), note)),
		EditResponseMetadata{
			OldContent: oldContent,
			NewContent: newContent,
			Additions:  additions,
			Removals:   removals,
		},
	), nil
}
