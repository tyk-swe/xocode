//go:build !unix && !windows

package orchestrator

func isOSUnreachableFolderError(error) bool {
	return false
}
