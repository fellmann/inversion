//go:build !cgo

package main

// Ersatz ohne C-Compiler (CGO_ENABLED=0): Decoder der Standardbibliothek.

import (
	"bytes"
	"compress/bzip2"
	"io"
)

func bunzip2(src []byte) ([]byte, error) {
	return io.ReadAll(bzip2.NewReader(bytes.NewReader(src)))
}
