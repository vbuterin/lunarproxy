package main

import (
	"crypto/sha256"
	"fmt"
)

// modelsSnapshotName names the persisted /v1/models snapshot of one upstream
// after a digest of it.
func modelsSnapshotName(upstream string) string {
	digest := sha256.Sum256([]byte(upstream))
	return fmt.Sprintf("models-cache-%x.json", digest[:6])
}
