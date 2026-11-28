//go:build cgo

package main

// bzip2 über die C-Bibliothek libbz2 (auf einem Kern gemessen rund 1,6-mal so schnell wie compress/bzip2).
// Die Funktion wird hier selbst deklariert und die Laufzeitbibliothek direkt gelinkt, damit der Build
// ohne das Paket libbz2-dev auskommt.

/*
#cgo LDFLAGS: -l:libbz2.so.1.0
int BZ2_bzBuffToBuffDecompress(char *dest, unsigned int *destLen, char *source, unsigned int sourceLen, int small, int verbosity);
*/
import "C"

import (
	"errors"
	"fmt"
	"unsafe"
)

const (
	bzOK          = 0
	bzOutbuffFull = -8
	maxUnpacked   = 64 << 20
)

func bunzip2(src []byte) ([]byte, error) {
	if len(src) == 0 {
		return nil, errors.New("bzip2: keine Daten")
	}
	// DWD-Felder sind entpackt ~1,6 MB; bei Bedarf wird der Puffer vergrößert
	for size := 2 << 20; size <= maxUnpacked; size *= 2 {
		dst := make([]byte, size)
		n := C.uint(size)
		rc := C.BZ2_bzBuffToBuffDecompress((*C.char)(unsafe.Pointer(&dst[0])), &n,
			(*C.char)(unsafe.Pointer(&src[0])), C.uint(len(src)), 0, 0)
		switch rc {
		case bzOK:
			return dst[:n], nil
		case bzOutbuffFull:
			continue
		default:
			return nil, fmt.Errorf("bzip2: Fehler %d", int(rc))
		}
	}
	return nil, errors.New("bzip2: Daten zu groß")
}
