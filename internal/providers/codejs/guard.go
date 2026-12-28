package codejs

import (
	"errors"
	"time"

	"github.com/dop251/goja"
)

// describeTimeout bounds turning a thrown value into text, which may run the
// body's own toString.
const describeTimeout = 100 * time.Millisecond

// Guard runs fn, which runs a body or reads the values it returned, and returns
// what goes wrong as an error.
//
// Reading a value can run the body's code as much as calling it can: a getter,
// a toString, a proxy. goja turns a throw into an error only for a call made
// through it; elsewhere the throw, or an interrupt, is a panic in the caller. So
// fn runs inside such a call. A thrown value comes back as its text alone,
// since goja's own exception reads the value again whenever it is formatted.
func Guard(rt *goja.Runtime, fn func() error) error {
	inner, err := guarded(rt, fn)
	if err == nil {
		err = inner
	}
	ex, ok := err.(*goja.Exception) // not errors.As: unwrapping one reads the value
	if !ok {
		return err
	}
	text := "a value that cannot be shown as text"
	stop := time.AfterFunc(describeTimeout, func() { rt.Interrupt("describing the error took too long") })
	defer stop.Stop()
	_, _ = guarded(rt, func() error {
		text = ex.Error()
		return nil
	})
	return errors.New(text)
}

func guarded(rt *goja.Runtime, fn func() error) (inner, outer error) {
	call, _ := goja.AssertFunction(rt.ToValue(func(goja.FunctionCall) goja.Value {
		inner = fn()
		return goja.Undefined()
	}))
	_, outer = call(goja.Undefined())
	return inner, outer
}
