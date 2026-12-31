package exeformat

import _ "embed"

//go:embed exeformat.go
var sourceCode []byte

// Source returns the source of this package so the exe packager can compile
// the Windows stub from source without checking in prebuilt binaries.
func Source() []byte {
	return sourceCode
}
