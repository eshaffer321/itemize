package cli

import (
	"context"
	"fmt"
	"io"
)

// readConnectPasteBounded reads up to maxBytes from in while honoring ctx
// cancellation/deadline, returning an error if the input exceeds maxBytes.
func readConnectPasteBounded(ctx context.Context, in io.Reader, maxBytes int) (string, error) {
	type readResult struct {
		data []byte
		err  error
	}
	ch := make(chan readResult, 1)
	go func() {
		data, err := io.ReadAll(io.LimitReader(in, int64(maxBytes)+1))
		ch <- readResult{data: data, err: err}
	}()

	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case res := <-ch:
		if res.err != nil {
			return "", res.err
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if len(res.data) > maxBytes {
			return "", fmt.Errorf("pasted input exceeds %d bytes", maxBytes)
		}
		return string(res.data), nil
	}
}
