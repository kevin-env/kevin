package helm

import (
	"crypto/sha256"
	"encoding/hex"
)

const (
	// ownershipKeyPrefix starts the ownership key of every release. Steps that
	// name one release declare one key, which the engine lets only one step hold.
	ownershipKeyPrefix = "helm/release/"

	// clusterDigestLen is the number of hex digits that stand for the cluster
	// in an ownership key.
	clusterDigestLen = 12
)

// ownershipKey is the ownership key of the release that the with block names.
func ownershipKey(cfg config) string {
	return ownershipKeyPrefix + digest(cfg.Kubeconfig+"\x00"+cfg.Context, clusterDigestLen) +
		"/" + cfg.Namespace + "/" + cfg.Release
}

// digest is the first n hex digits of the SHA-256 of s.
func digest(s string, n int) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:n]
}
