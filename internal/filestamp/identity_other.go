//go:build !unix

package filestamp

import "os"

// identity is not available here: the content hash covers a replaced file.
func identity(os.FileInfo) string { return "" }
