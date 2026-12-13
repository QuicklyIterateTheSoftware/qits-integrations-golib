package contracts

/*
#cgo darwin,arm64 LDFLAGS: -L/usr/local/lib -Wl,-rpath -Wl,/usr/local/lib -lpact_ffi
#cgo darwin,amd64 LDFLAGS: -L/usr/local/lib -Wl,-rpath -Wl,/usr/local/lib -lpact_ffi
#cgo windows,amd64 LDFLAGS: -lpact_ffi
#cgo linux,amd64 LDFLAGS: -L/opt/pact/lib -L/usr/local/lib -Wl,-rpath -Wl,/opt/pact/lib -Wl,-rpath -Wl,/usr/local/lib -lpact_ffi
#cgo linux,arm64 LDFLAGS: -L/opt/pact/lib -L/usr/local/lib -Wl,-rpath -Wl,/opt/pact/lib -Wl,-rpath -Wl,/usr/local/lib -lpact_ffi

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>

extern bool pactffi_with_binary_body(uint32_t interaction,
                                     int part,
                                     const char *content_type,
                                     const uint8_t *body,
                                     size_t size);
*/
import "C"

import (
	"fmt"
	"reflect"
	"unsafe"

	"github.com/pact-foundation/pact-go/v2/consumer"
)

// setBinaryRequestBody sets a binary request body with its exact bytes and
// media type via pactffi_with_binary_body. pact-go v2.9.1's V4RequestBuilder
// cannot express this directly: Body passes through C.CString (truncating at
// the first NUL byte), while BinaryBody calls deprecated pactffi_with_binary_file
// with a hardcoded application/octet-stream content-type matcher that rejects
// binary formats such as image/png or image/gif.
func setBinaryRequestBody(b *consumer.V4RequestBuilder, contentType string, body []byte) {
	handle, err := interactionHandle(b)
	if err != nil {
		panic(err)
	}
	cType := C.CString(contentType)
	defer C.free(unsafe.Pointer(cType))
	var ptr *C.uint8_t
	if len(body) > 0 {
		ptr = (*C.uint8_t)(unsafe.Pointer(&body[0]))
	}
	if !bool(C.pactffi_with_binary_body(C.uint32_t(handle), 0, cType, ptr, C.size_t(len(body)))) {
		panic(fmt.Sprintf("contracts: pactffi_with_binary_body failed for %s (%d bytes)", contentType, len(body)))
	}
}

func interactionHandle(b *consumer.V4RequestBuilder) (uint32, error) {
	v := reflect.ValueOf(b)
	if !v.IsValid() || v.IsNil() {
		return 0, fmt.Errorf("contracts: nil V4RequestBuilder")
	}
	f1 := v.Elem().FieldByName("interaction")
	if !f1.IsValid() || f1.IsNil() {
		return 0, fmt.Errorf("contracts: V4RequestBuilder has no interaction field")
	}
	f2 := f1.Elem().FieldByName("interaction")
	if !f2.IsValid() || f2.IsNil() {
		return 0, fmt.Errorf("contracts: consumer.Interaction has no native interaction field")
	}
	f3 := f2.Elem().FieldByName("handle")
	if !f3.IsValid() || f3.Kind() != reflect.Uint32 {
		return 0, fmt.Errorf("contracts: native.Interaction has no uint32 handle field")
	}
	return uint32(f3.Uint()), nil
}
