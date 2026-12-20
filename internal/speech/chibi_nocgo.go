//go:build !cgo || nochibi

package speech

import "errors"

func openNativeChibiEngine(_, _, _ string) (chibiEngine, error) {
	return nil, errors.New("chibi: built without CGO/libchibi_tts_c; rebuild with CGO_ENABLED=1")
}
