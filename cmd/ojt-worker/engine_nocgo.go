//go:build !cgo || noopenjtalk

package main

import "errors"

func openNativeEngine(_ string, _ int) (synthEngine, error) {
	return nil, errors.New("ojt-worker: built without CGO/libopenjtalk; rebuild with CGO_ENABLED=1")
}
