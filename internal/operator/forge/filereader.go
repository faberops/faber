package forge

import (
	"context"
	"errors"

	"github.com/faberops/faber/internal/operator/forge/forgetypes"
)

// ReadRepoFile reads a single repository file at ref (defaulting to the
// repository default branch when ref is empty). Drivers implementing
// FileReader use a lightweight single-file API call; other drivers fall back
// to extracting the file from FetchRepoBundle. Missing files return (nil, false, nil).
func ReadRepoFile(ctx context.Context, drv Forge, ref, filePath string) ([]byte, bool, error) {
	if drv == nil {
		return nil, false, errors.New("forge: driver is required")
	}
	cleaned, err := forgetypes.CleanRepoPath(filePath)
	if err != nil {
		return nil, false, err
	}
	if fr, ok := drv.(FileReader); ok {
		return fr.FetchFile(ctx, ref, cleaned)
	}
	bundle, err := drv.FetchRepoBundle(ctx, ref, nil)
	if err != nil {
		return nil, false, err
	}
	return forgetypes.ExtractFileFromBundle(bundle, cleaned)
}
