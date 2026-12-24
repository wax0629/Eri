//go:build !unix

package workspace

func classifyHostPlatformErr(error) error {
	return nil
}
