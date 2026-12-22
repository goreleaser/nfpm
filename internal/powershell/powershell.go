// Package powershell contains the encoding normalization shared by packagers
// that embed PowerShell scripts.
package powershell

import (
	"bytes"
	"errors"
	"unicode/utf8"
)

// NormalizeScript prepares PowerShell script bytes for Windows PowerShell 5.1.
// Scripts without a BOM are read using the machine ANSI code page, so treat
// BOM-less input as UTF-8 and mark it explicitly; preserve existing UTF-8,
// UTF-16, and UTF-32 BOMs and their original bytes.
func NormalizeScript(script []byte) ([]byte, error) {
	hasBOM := bytes.HasPrefix(script, []byte{0xef, 0xbb, 0xbf}) ||
		bytes.HasPrefix(script, []byte{0xff, 0xfe}) ||
		bytes.HasPrefix(script, []byte{0xfe, 0xff}) ||
		bytes.HasPrefix(script, []byte{0, 0, 0xfe, 0xff})
	if hasBOM {
		return script, nil
	}
	if !utf8.Valid(script) {
		return nil, errors.New("BOM-less PowerShell hooks must be valid UTF-8; add an encoding BOM for other supported encodings")
	}
	return append([]byte{0xef, 0xbb, 0xbf}, script...), nil
}
