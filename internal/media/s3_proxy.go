package media

import "github.com/aws/smithy-go/middleware"

// ProxyCompatibleS3 keeps Accept-Encoding out of the SigV4 signed headers.
// Reverse proxies can normalize that transport header. Object integrity remains
// protected by the signed payload checksum and the adapter's SHA-256 checks.
func ProxyCompatibleS3(stack *middleware.Stack) error {
	// Presigning removes this middleware before applying API options.
	if _, exists := stack.Finalize.Get("DisableAcceptEncodingGzip"); !exists {
		return nil
	}
	_, err := stack.Finalize.Remove("DisableAcceptEncodingGzip")
	return err
}
