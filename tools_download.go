package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"sync"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// maxInlineSize is the maximum document size (100 MiB) allowed for content mode.
// Documents larger than this must use disk mode.
const maxInlineSize = 100 * 1024 * 1024

func registerDownloadTools(srv *server.MCPServer, client *Client, dl *Downloader) {
	srv.AddTool(
		mcp.NewTool("document_download",
			mcp.WithDescription("Download one or more document files (each document's latest version unless version is given). By default saves to local storage and returns file paths (use cleanup_downloads to remove temp-dir files). Set content=true to return file content inline instead: image files come back as viewable MCP image content blocks, other types as base64 JSON."),
			withJSONArray("ids", mcp.Description("Array of document IDs to download"), mcp.Required()),
			mcp.WithString("variant", mcp.Description("File variant: archived (default: the OCR'd PDF, or the original when there is no archived file), original (as uploaded), or thumbnail")),
			mcp.WithBoolean("content", mcp.Description("Return file content inline instead of saving to disk. Image files come back as viewable MCP image content; other types as base64 in JSON.")),
			withVersion("Version id of the file to download (from document_version_list), with a single id in ids; default the latest version. "+versionIDNote+" A trashed version can be downloaded this way too"),
			mcp.WithString("dest_dir", mcp.Description("Save into this subdirectory of the configured download directory (requires PAPERLESS_MCP_DOWNLOAD_DIR on the server). Files saved there are not removed by cleanup_downloads.")),
		),
		handleDocumentDownload(client, dl),
	)

	srv.AddTool(
		mcp.NewTool("cleanup_downloads",
			mcp.WithDescription("Clean up downloaded document files in this server's temp download directory. With no arguments, removes all of them; pass specific file paths to remove only those. Files saved under PAPERLESS_MCP_DOWNLOAD_DIR (where every download goes when it is set) are never removed."),
			withJSONArray("files", mcp.Description("Array of file paths to remove (must be inside download directory). Omit to remove all.")),
		),
		handleCleanupDownloads(dl),
	)
}

// downloadResult represents the outcome of downloading a single document.
type downloadResult struct {
	ID          int    `json:"id"`
	Content     string `json:"content,omitempty"`      // base64-encoded file content; populated only when content=true
	ContentType string `json:"content_type,omitempty"` // MIME type
	Filename    string `json:"filename,omitempty"`     // original filename from server
	Path        string `json:"path,omitempty"`         // local file path; populated in the default disk-download mode
	Note        string `json:"note,omitempty"`         // set when the content is delivered as an MCP image block instead
	Error       string `json:"error,omitempty"`

	raw []byte // raw file bytes in content mode, before base64/image conversion
}

// documentMeta holds metadata extracted from an HTTP download response.
type documentMeta struct {
	contentType string
	filename    string
	ext         string
}

func handleDocumentDownload(client *Client, dl *Downloader) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		ids, present, err := getJSONInts(request, "ids")
		if err != nil {
			return errResult(err.Error()), nil
		}
		if !present {
			return errResult("ids is required"), nil
		}
		if len(ids) == 0 {
			return errResult("ids must contain at least one document ID"), nil
		}

		variant := request.GetString("variant", "archived")
		if variant == "" {
			variant = "archived"
		}
		switch variant {
		case "archived", "original", "thumbnail":
		default:
			return errResult(fmt.Sprintf("invalid variant %q: must be archived, original, or thumbnail", variant)), nil
		}

		version, errRes := optionalVersion(request)
		if errRes != nil {
			return errRes, nil
		}
		if version != 0 && len(ids) != 1 {
			return errResult("version needs a single id in ids"), nil
		}

		returnContent, errRes := optionalBool(request, "content", false)
		if errRes != nil {
			return errRes, nil
		}

		destDir := request.GetString("dest_dir", "")
		var saveDir string
		if !returnContent {
			var err error
			saveDir, err = dl.ResolveDestDir(destDir)
			if err != nil {
				return errResult(err.Error()), nil
			}
		} else if destDir != "" {
			return errResult("dest_dir cannot be combined with content=true"), nil
		}

		results := make([]downloadResult, len(ids))

		type downloadJob struct {
			idx   int
			docID int
		}

		jobs := make(chan downloadJob)
		var wg sync.WaitGroup

		// processJob fetches and handles a single download job. Using a named
		// function lets us use defer to ensure the response body is always closed.
		processJob := func(job downloadJob) {
			body, meta, err := fetchDocument(ctx, client, job.docID, variant, version)
			if err != nil {
				results[job.idx] = downloadResult{ID: job.docID, Error: err.Error()}
				return
			}
			defer body.Close()

			if returnContent {
				limited := io.LimitReader(body, maxInlineSize+1)
				data, readErr := io.ReadAll(limited)
				if readErr != nil {
					results[job.idx] = downloadResult{ID: job.docID, Error: fmt.Sprintf("read body: %s", readErr)}
					return
				}
				if int64(len(data)) > maxInlineSize {
					results[job.idx] = downloadResult{
						ID:    job.docID,
						Error: fmt.Sprintf("document exceeds maximum inline size (%d MiB); use disk mode instead", maxInlineSize/(1024*1024)),
					}
					return
				}
				results[job.idx] = downloadResult{
					ID:          job.docID,
					ContentType: meta.contentType,
					Filename:    meta.filename,
					raw:         data,
				}
			} else {
				path, saveErr := saveDocument(dl, saveDir, body, meta)
				if saveErr != nil {
					results[job.idx] = downloadResult{ID: job.docID, Error: saveErr.Error()}
				} else {
					results[job.idx] = downloadResult{
						ID:          job.docID,
						Path:        path,
						ContentType: meta.contentType,
						Filename:    meta.filename,
					}
				}
			}
		}

		workerCount := min(dl.Concurrency(), len(ids))
		for range workerCount {
			wg.Go(func() {
				for job := range jobs {
					if ctx.Err() != nil {
						results[job.idx] = downloadResult{ID: job.docID, Error: ctx.Err().Error()}
						continue
					}
					processJob(job)
				}
			})
		}

		for i, id := range ids {
			select {
			case jobs <- downloadJob{idx: i, docID: id}:
			case <-ctx.Done():
				for j := i; j < len(ids); j++ {
					results[j] = downloadResult{ID: ids[j], Error: ctx.Err().Error()}
				}
				goto done
			}
		}
	done:
		close(jobs)
		wg.Wait()

		if returnContent {
			return contentModeResult(ctx, results)
		}
		resp := map[string]any{
			"results":      results,
			"download_dir": saveDir,
		}
		return jsonResult(resp)
	}
}

// contentModeResult builds the tool result for content=true downloads. Image
// files become MCP image content blocks the model can see; everything else is
// base64 inside the JSON text summary.
func contentModeResult(ctx context.Context, results []downloadResult) (*mcp.CallToolResult, error) {
	var images []mcp.Content
	for i := range results {
		r := &results[i]
		if r.raw == nil {
			continue
		}
		if imageMimeTypes[r.ContentType] {
			// Decoding and re-encoding can't be interrupted: once the request
			// is cancelled, stop waiting for them (see abandonOnDone).
			raw, contentType := r.raw, r.ContentType
			img, err := abandonOnDone(ctx, func() (*renderedImage, error) {
				return normalizeInlineImage(ctx, raw, contentType)
			})
			if err != nil {
				r.Error = fmt.Sprintf("prepare image: %s", err)
				continue
			}
			r.Note = fmt.Sprintf("returned as image content block %d", len(images)+1)
			// Normalization may re-encode (e.g. PNG -> JPEG); keep the JSON
			// summary consistent with the actual bytes in the image block.
			r.ContentType = img.mimeType
			images = append(images, mcp.NewImageContent(img.base64Data(), img.mimeType))
		} else {
			r.Content = base64.StdEncoding.EncodeToString(r.raw)
			if r.ContentType == "application/pdf" {
				r.Note = "to view this document's pages as images, use document_page_image"
			}
		}
	}

	summary, err := json.MarshalIndent(map[string]any{"results": results}, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal result: %w", err)
	}
	content := append([]mcp.Content{mcp.NewTextContent(string(summary))}, images...)
	return &mcp.CallToolResult{Content: content}, nil
}

// fetchDocument performs the HTTP request and returns the response body along with
// document metadata. The caller MUST close the returned body on success to avoid
// leaking the underlying HTTP connection. On error, the body is already closed.
func fetchDocument(ctx context.Context, client *Client, id int, variant string, version int) (io.ReadCloser, *documentMeta, error) {
	var path string
	params := url.Values{}
	if version != 0 {
		params.Set("version", strconv.Itoa(version))
	}

	switch variant {
	case "original":
		path = fmt.Sprintf("/api/documents/%d/download/", id)
		params.Set("original", "true")
	case "thumbnail":
		path = fmt.Sprintf("/api/documents/%d/thumb/", id)
	default: // archived
		path = fmt.Sprintf("/api/documents/%d/download/", id)
	}

	resp, err := client.GetRaw(ctx, path, params)
	if err != nil {
		return nil, nil, fmt.Errorf("request failed: %w", err)
	}

	if resp.StatusCode >= 400 {
		detail := extractErrorDetail(resp)
		resp.Body.Close()
		return nil, nil, fmt.Errorf("HTTP %d for document %d: %s", resp.StatusCode, id, detail)
	}

	ct := resp.Header.Get("Content-Type")
	if mediaType, _, parseErr := mime.ParseMediaType(ct); parseErr == nil {
		ct = mediaType
	}

	meta := &documentMeta{
		contentType: ct,
		filename:    filenameFromResponse(resp),
		ext:         extensionFromResponse(resp),
	}
	return resp.Body, meta, nil
}

// partialPattern names the file a download is streamed into until it is
// complete. It is fixed and short: a document's own name can be close to the
// filesystem's length limit already.
const partialPattern = ".paperless-ngx-mcp-*.part"

// saveDocument streams document data to disk in dir, preserving the document's
// real filename (sanitised, de-duplicated) when the server provides one.
// Creates the directory if it was removed since startup. The data goes to a
// partialPattern file first, so a process killed mid-download never leaves a
// truncated file under the real name. Only files in the downloader's temp
// directory are tracked for cleanup_downloads.
func saveDocument(dl *Downloader, dir string, body io.Reader, meta *documentMeta) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("ensure download dir: %w", err)
	}

	part, err := os.CreateTemp(dir, partialPattern)
	if err != nil {
		return "", fmt.Errorf("create file: %w", err)
	}
	// After a successful rename there is nothing left to remove.
	defer os.Remove(part.Name())

	if _, err := io.Copy(part, body); err != nil {
		_ = part.Close() // best-effort; already returning write error
		return "", fmt.Errorf("write file: %w", err)
	}
	if err := part.Close(); err != nil {
		return "", fmt.Errorf("close file: %w", err)
	}

	// Creating the final name reserves it against parallel downloads; the
	// rename then replaces the empty reservation.
	reserved, dest, err := createUniqueFile(dir, sanitizeFilename(meta.filename), meta.ext)
	if err != nil {
		return "", err
	}
	if err := reserved.Close(); err != nil {
		os.Remove(dest)
		return "", fmt.Errorf("close file: %w", err)
	}
	if err := os.Rename(part.Name(), dest); err != nil {
		os.Remove(dest)
		return "", fmt.Errorf("rename file: %w", err)
	}

	if dir == dl.Dir() {
		dl.TrackFile(dest)
	}
	return dest, nil
}

// extractErrorDetail reads a bounded amount of the response body and tries to
// extract a "detail" field from JSON. Falls back to the raw status text.
func extractErrorDetail(resp *http.Response) string {
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
	if err != nil || len(body) == 0 {
		return resp.Status
	}
	var detail struct {
		Detail string `json:"detail"`
	}
	if json.Unmarshal(body, &detail) == nil && detail.Detail != "" {
		return detail.Detail
	}
	return resp.Status
}

func handleCleanupDownloads(dl *Downloader) server.ToolHandlerFunc {
	return func(_ context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		filesStr, err := getJSONArgText(request, "files")
		if err != nil {
			return errResult(err.Error()), nil
		}

		if filesStr == "" {
			removed, err := dl.CleanupAll()
			if err != nil {
				return errResult(fmt.Sprintf("cleanup failed: %s", err)), nil
			}
			resp := map[string]any{
				"removed":       removed,
				"removed_count": len(removed),
			}
			return jsonResult(resp)
		}

		var files []string
		if err := json.Unmarshal([]byte(filesStr), &files); err != nil {
			return errResult(fmt.Sprintf("invalid files JSON: %s", err)), nil
		}
		if len(files) == 0 {
			return errResult("files array must not be empty"), nil
		}

		removed, failed, err := dl.CleanupFiles(files)
		if err != nil {
			return errResult(fmt.Sprintf("cleanup failed: %s", err)), nil
		}

		resp := map[string]any{
			"removed":       removed,
			"removed_count": len(removed),
		}
		if len(failed) > 0 {
			resp["failed"] = failed
			resp["failed_count"] = len(failed)
		}
		return jsonResult(resp)
	}
}
