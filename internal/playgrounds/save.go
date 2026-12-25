package playgrounds

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sync"

	"github.com/fibegg/fibe-agent-go/internal/trustedfs"
)

// saveMu keeps the version check and the write of one editor save together.
var saveMu sync.Mutex

// contentVersion identifies the file text an editor opened.
func contentVersion(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// writeIfUnchanged writes content, refusing when the file no longer matches the
// version the caller opened. Without a version the file is overwritten.
func writeIfUnchanged(ctx context.Context, scope trustedfs.Scope, relPath, content string, opened []string) error {
	saveMu.Lock()
	defer saveMu.Unlock()
	if len(opened) > 0 && opened[0] != "" {
		current, err := trustedfs.ReadTrustedFile(ctx, scope, relPath)
		if err != nil {
			return err
		}
		if contentVersion(current) != opened[0] {
			return NewConflictError("The file changed after you opened it")
		}
	}
	return trustedfs.WriteTrustedFile(ctx, scope, relPath, []byte(content))
}
