package daemon

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"albedo/cli/internal/daemon/protocol"
)

const MaxPreviewImageBytes = 5 * 1024 * 1024

var (
	imageResourceField   = regexp.MustCompile(`^image-[0-9]+$`)
	imageResourceVersion = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ReadImage reads only a durable image resource belonging to this session.
// Using the shared request path retains authentication, recovery and read limits.
func (c *ChatClient) ReadImage(ctx context.Context, image ImageMetadata) ([]byte, error) {
	entry, field, params, err := c.imageResource(image.Reference)
	if err != nil {
		return nil, err
	}
	if image.Bytes <= 0 || image.Bytes > MaxPreviewImageBytes {
		return nil, fieldError("image size")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	data, err := c.conn.binding().requestBytes(ctx, operation{
		Name: "read tool image", Policy: readRecovery,
		Headers: http.Header{"Accept": {"image/png, image/jpeg, image/webp"}},
		BuildRequest: func(base string, _ io.Reader) (*http.Request, error) {
			return protocol.NewGetHistoryImageRequest(base, c.agentID, entry, field, params)
		},
	}, responseLimits{successStatus: http.StatusOK, bodyBytes: MaxPreviewImageBytes, errorBytes: 64 * 1024})
	if err != nil {
		return nil, err
	}
	if len(data) != image.Bytes {
		return nil, fieldError("image byte count")
	}
	return data, nil
}

// imageResource is the history entry, image field and request parameters a
// reference names, refused unless it is a relative path under this session's
// history. Stored images carry only the daemon's `v` content-hash query.
func (c *ChatClient) imageResource(reference string) (entry, field string, params *protocol.GetHistoryImageParams, err error) {
	parsed, err := url.Parse(reference)
	if err != nil || parsed.IsAbs() || parsed.Host != "" || parsed.Fragment != "" || parsed.RawPath != "" {
		return "", "", nil, fieldError("image reference")
	}
	params, err = imageVersion(parsed.RawQuery)
	if err != nil {
		return "", "", nil, err
	}
	prefix := "/sessions/" + url.PathEscape(c.agentID) + "/history/"
	if !strings.HasPrefix(parsed.Path, prefix) {
		return "", "", nil, fieldError("image session")
	}
	parts := strings.Split(strings.TrimPrefix(parsed.Path, prefix), "/")
	if len(parts) != 2 || parts[0] == "" || parts[0] == "." || parts[0] == ".." || !imageResourceField.MatchString(parts[1]) {
		return "", "", nil, fieldError("image resource")
	}
	return parts[0], parts[1], params, nil
}

// imageVersion reads a reference's query, which may hold only the `v`
// content hash; nil params when there is no query.
func imageVersion(rawQuery string) (*protocol.GetHistoryImageParams, error) {
	if rawQuery == "" {
		return nil, nil //nolint:nilnil // no query is no parameters, not an error
	}
	query, err := url.ParseQuery(rawQuery)
	version := query.Get("v")
	if err != nil || len(query) != 1 || len(query["v"]) != 1 || !imageResourceVersion.MatchString(version) {
		return nil, fieldError("image reference")
	}
	return &protocol.GetHistoryImageParams{V: &version}, nil
}
