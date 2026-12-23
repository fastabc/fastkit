package errx

import (
	"errors"
	"strings"
	"testing"
)

func TestSafeErrorHidesCause(t *testing.T) {
	secretErr := errors.New("token=super-secret-value")
	err := SafeError("upstream request failed", secretErr)
	if strings.Contains(err.Error(), "super-secret-value") {
		t.Fatalf("SafeError leaked cause: %q", err.Error())
	}
	if !errors.Is(err, secretErr) {
		t.Fatal("SafeError broke errors.Is")
	}
}

func TestRecoverPanicOmitsValue(t *testing.T) {
	var err error
	func() {
		defer func() {
			err = RecoverPanic(recover())
		}()
		panic("password=top-secret")
	}()
	if err == nil {
		t.Fatal("expected PanicError")
	}
	if strings.Contains(err.Error(), "top-secret") {
		t.Fatalf("PanicError leaked panic value: %q", err.Error())
	}
	var pe *PanicError
	if !errors.As(err, &pe) || !strings.Contains(pe.Frame(), "safe_test.go:") {
		t.Fatalf("unexpected PanicError frame: %+v", pe)
	}
	if RecoverPanic(nil) != nil {
		t.Fatal("RecoverPanic(nil) must return nil")
	}
}
