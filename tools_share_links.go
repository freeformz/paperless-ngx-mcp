package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func registerShareLinkTools(srv *server.MCPServer, client *Client) {
	srv.AddTool(
		mcp.NewTool("share_link_list",
			mcp.WithDescription("List share links with optional date filtering. Results have id, created, expiration (null: never expires), slug, document, file_version and document_title. The public URL of a link is {PAPERLESS_URL}/share/{slug}."),
			mcp.WithString("created_after", mcp.Description("Filter by created date (on or after, YYYY-MM-DD)")),
			mcp.WithString("created_before", mcp.Description("Filter by created date (on or before, YYYY-MM-DD)")),
			mcp.WithString("expiration_after", mcp.Description("Filter by expiration date (on or after, YYYY-MM-DD). Links that never expire are excluded.")),
			mcp.WithString("expiration_before", mcp.Description("Filter by expiration date (on or before, YYYY-MM-DD). Links that never expire are excluded.")),
			mcp.WithString("ordering", mcp.Description("Sort field: created, expiration or document__title; prefix - for descending")),
			withNumber("page", mcp.Description("Page number (default: 1)")),
			withNumber("page_size", mcp.Description("Results per page (default: 25)")),
		),
		handleShareLinkList(client),
	)

	srv.AddTool(
		mcp.NewTool("share_link_get",
			mcp.WithDescription("Get share link details. The public URL of a link is {PAPERLESS_URL}/share/{slug}."),
			withNumber("id", mcp.Description("Share link ID"), mcp.Required()),
		),
		handleGetByID(client, "/api/share_links/%d/"),
	)

	srv.AddTool(
		mcp.NewTool("share_link_create",
			mcp.WithDescription("Create a share link for a document. The server generates a random slug; the public URL is {PAPERLESS_URL}/share/{slug}. Share links can't be edited: to change one, delete it and create a new one, which gets a new slug. By default, a root document id shares its latest version as of now. A version id shares that version. Versions added later don't change the link. To list the link with document_share_links, pass the result's document id. A second text block says when a root id was mapped to a version."),
			withNumber("document", mcp.Description("Document ID"), mcp.Required()),
			mcp.WithString("expiration", mcp.Description("Expiration date (YYYY-MM-DD or ISO 8601); omit for a link that never expires")),
			mcp.WithBoolean("use_archive_version", mcp.Description("Share the archived (OCR'd PDF) file where one exists (default: true); false shares the uploaded file instead")),
			mcp.WithBoolean("latest_version", mcp.Description("Share the latest version of a root document (default: true). false shares the file of the id given; for a root id, that is the original file.")),
		),
		handleShareLinkCreate(client),
	)

	srv.AddTool(
		mcp.NewTool("share_link_delete",
			mcp.WithDescription("Delete a share link. Its public URL stops working."),
			withNumber("id", mcp.Description("Share link ID"), mcp.Required()),
		),
		handleDeleteByID(client, "/api/share_links/%d/"),
	)
}

func handleShareLinkList(client *Client) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		params := url.Values{}
		if errRes := addPaginationParams(params, request); errRes != nil {
			return errRes, nil
		}
		addStringParam(params, request, "created_after", "created__date__gte")
		addStringParam(params, request, "created_before", "created__date__lte")
		addStringParam(params, request, "expiration_after", "expiration__date__gte")
		addStringParam(params, request, "expiration_before", "expiration__date__lte")
		addStringParam(params, request, "ordering", "ordering")

		path := "/api/share_links/"
		resp, err := client.Get(ctx, path, params)
		return doRequest(resp, err, "GET", path)
	}
}

func handleShareLinkCreate(client *Client) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		docID, errRes := getRequiredInt(request, "document")
		if errRes != nil {
			return errRes, nil
		}

		body := map[string]any{"document": docID}

		if v := request.GetString("expiration", ""); v != "" {
			body["expiration"] = v
		}
		// Arguments that aren't parameters are otherwise ignored, so a caller
		// still using the old name would silently get the archive.
		if argIsSet(request.GetArguments()["file_version_archive"]) {
			return errResult("file_version_archive was renamed to use_archive_version"), nil
		}
		archive := map[string]any{}
		if errRes := setOptionalBool(archive, request, "use_archive_version"); errRes != nil {
			return errRes, nil
		}
		if v, ok := archive["use_archive_version"].(bool); ok {
			body["file_version"] = "archive"
			if !v {
				body["file_version"] = "original"
			}
		}

		latest, errRes := optionalBool(request, "latest_version", true)
		if errRes != nil {
			return errRes, nil
		}
		target := docID
		if latest {
			// A share link serves the file of the id it is made on, so it is made on the latest version's id.
			target, errRes = latestFileID(ctx, client, docID)
			if errRes != nil {
				return addErrorText(errRes, "No share link was created: the version to share couldn't be verified."), nil
			}
			body["document"] = target
		}

		path := "/api/share_links/"
		resp, err := client.Post(ctx, path, body)
		result, err := doRequest(resp, err, "POST", path)
		if err != nil || target == docID {
			return result, err
		}
		return addText(result, fmt.Sprintf("id %d is a root document; the link is on version %d, its latest, and keeps serving that file when newer versions are added.", docID, target)), nil
	}
}

// latestFileID returns the id to share for id: a root document's latest version (its own id when it has no other), or
// id itself when it is a version. Anything it can't tell for sure is an error. A distinct root confirms that id is a
// version, not that the version is out of the trash.
func latestFileID(ctx context.Context, client *Client, id int) (int, *mcp.CallToolResult) {
	body, status, errRes := getVersions(ctx, client, id)
	if status == http.StatusNotFound {
		// A version id is a 404 here. Its root tells it from a document that is missing, hidden or in the trash.
		root, rootErr := getRootID(ctx, client, id)
		if rootErr != nil {
			return 0, rootErr
		}
		if root <= 0 || root == id {
			return 0, errRes
		}
		return id, nil
	}
	if errRes != nil {
		return 0, errRes
	}
	type version struct {
		ID int `json:"id"`
	}
	var doc struct {
		ID       int       `json:"id"`
		Versions []version `json:"versions"`
	}
	// versions is newest first and includes the root. A version merged from an older document has a smaller id than
	// its root, so the order, not the ids, says which is latest.
	if err := json.Unmarshal(body, &doc); err != nil || doc.ID != id || len(doc.Versions) == 0 || doc.Versions[0].ID <= 0 ||
		!slices.ContainsFunc(doc.Versions, func(v version) bool { return v.ID == id }) {
		return 0, errResult(fmt.Sprintf("GET /api/documents/%d/?fields=id,versions: unexpected response", id))
	}
	return doc.Versions[0].ID, nil
}
