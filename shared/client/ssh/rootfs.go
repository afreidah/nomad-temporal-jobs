// -------------------------------------------------------------------------------
// Shared Docker rootfs Sweep - Orphaned Container-rootfs Reclamation
//
// Author: Alex Freidah
//
// Reclaims stale entries under /var/lib/docker/rootfs/overlayfs: container root
// filesystems whose container no longer exists, which `docker system prune`
// never reaches. On a node using the containerd image store the same directory
// holds every live container's mounted root, so an entry is removed only when
// docker has no container of that ID.
//
// Detection is over SFTP only, no remote shell: list the entries, list docker's
// container directories (/var/lib/docker/containers), and delete only entries
// with no container of the same ID (see rootfsOrphans in reclaim.go).
// -------------------------------------------------------------------------------

package ssh

import (
	"context"
	"errors"
	"fmt"
	"os"
)

const (
	rootfsOverlayDir = "/var/lib/docker/rootfs/overlayfs"
	containersDir    = "/var/lib/docker/containers"
)

// RootfsPrune removes entries under /var/lib/docker/rootfs/overlayfs that belong
// to no docker container. When the directory is absent (docker on overlay2 has
// none) it is a no-op. dryRun reports candidates without deleting.
func (s *sshConn) RootfsPrune(ctx context.Context, dryRun bool) (ReclaimResult, error) {
	entries, err := s.ReadDir(rootfsOverlayDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ReclaimResult{}, nil
		}
		return ReclaimResult{}, fmt.Errorf("list %s: %w", rootfsOverlayDir, err)
	}

	// Listed after the entries: docker creates a container's directory before it
	// mounts the root, so every entry listed above has its directory by now.
	containers, err := s.ReadDir(containersDir)
	if err != nil {
		return ReclaimResult{}, fmt.Errorf("list %s: %w", containersDir, err)
	}

	var candidates []pruneCandidate
	for _, name := range rootfsOrphans(entries, containers) {
		path := rootfsOverlayDir + "/" + name
		size, _ := s.DirSize(ctx, path) // best-effort accounting
		candidates = append(candidates, pruneCandidate{id: path, size: size})
	}
	return sweep(candidates, dryRun, s.RemoveAll), nil
}
