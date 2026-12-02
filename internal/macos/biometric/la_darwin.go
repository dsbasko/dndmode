//go:build darwin

package biometric

/*
#cgo CFLAGS: -x objective-c -fobjc-arc -mmacosx-version-min=14.0
#cgo LDFLAGS: -framework LocalAuthentication -framework Foundation

extern void *biometric_context_new(void);
extern void  biometric_context_free(void *p);
extern long  biometric_can_evaluate(void *p);
extern long  biometric_evaluate(void *p);
extern void  biometric_invalidate(void *p);
*/
import "C"

import "unsafe"

// laContext is the production authContext: one retained LAContext on the C
// side. Every method is a single cgo call with no logic, so the part of this
// package that cannot be unit-tested is exactly as large as the
// LocalAuthentication surface it wraps.
//
// The pointer is C-owned memory (CFBridgingRetain), so holding it in a Go
// struct breaks no cgo pointer-passing rule.
type laContext struct{ p unsafe.Pointer }

func newLAContext() authContext { return &laContext{p: C.biometric_context_new()} }

func (c *laContext) canEvaluate() int { return int(C.biometric_can_evaluate(c.p)) }
func (c *laContext) evaluate() int    { return int(C.biometric_evaluate(c.p)) }
func (c *laContext) invalidate()      { C.biometric_invalidate(c.p) }
func (c *laContext) free()            { C.biometric_context_free(c.p) }
