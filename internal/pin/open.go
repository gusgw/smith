package pin

import (
	"context"
	"fmt"
	"io"
	"net/http"
)

// Open begins the download of a release. What comes must still be checked
// against the release's size and checksum by whoever keeps it.
func (r Release) Open(ctx context.Context) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.URL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("%s answered %s", r.URL, resp.Status)
	}
	return resp.Body, nil
}
