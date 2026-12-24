//go:build !unix && !windows

package workspace

func classifyHostPlatformErr(error) error {
	return nil
}
