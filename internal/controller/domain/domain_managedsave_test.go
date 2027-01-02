package domain

import (
	"strings"
	"testing"

	"github.com/pkg/errors"

	"libvirt.org/go/libvirt"

	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
)

// The libvirt message raised when undefining a domain that still has a
// managed save image (a guest suspended with virsh save).
const managedSaveUndefineMsg = "Requested operation is not valid: Refusing to undefine while domain managed save image exists"

func managedSaveErr() error {
	return libvirt.Error{
		Code:    libvirt.ERR_OPERATION_INVALID,
		Message: managedSaveUndefineMsg,
	}
}

func TestIsManagedSaveUndefineError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"managed save refusal", managedSaveErr(), true},
		{"wrapped managed save refusal", errors.Wrap(managedSaveErr(), "cannot undefine domain"), true},
		{"operation invalid but different message", libvirt.Error{Code: libvirt.ERR_OPERATION_INVALID, Message: "some other operation failure"}, false},
		{"managed save message but different code", libvirt.Error{Code: libvirt.ERR_INTERNAL_ERROR, Message: managedSaveUndefineMsg}, false},
		{"generic error", errors.New("boom"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isManagedSaveUndefineError(tt.err); got != tt.want {
				t.Errorf("isManagedSaveUndefineError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestUndefineDomainRemovesManagedSaveImageAndRetries(t *testing.T) {
	undefineCalls := 0
	removeCalls := 0
	mock := &mockDomainClient{
		undefineFn: func(d interface{}) error {
			undefineCalls++
			if undefineCalls == 1 {
				return managedSaveErr()
			}
			return nil
		},
		managedSaveRemoveFn: func(d interface{}) error {
			removeCalls++
			return nil
		},
	}
	ext := &external{client: mock, logger: logging.NewNopLogger()}

	if err := ext.undefineDomain(&libvirt.Domain{}, "test-domain"); err != nil {
		t.Fatalf("undefineDomain: %v", err)
	}
	if undefineCalls != 2 {
		t.Errorf("undefine calls = %d, want 2", undefineCalls)
	}
	if removeCalls != 1 {
		t.Errorf("managed save remove calls = %d, want 1", removeCalls)
	}
}

func TestUndefineDomainPassesThroughOtherErrors(t *testing.T) {
	undefineCalls := 0
	removeCalls := 0
	mock := &mockDomainClient{
		undefineFn: func(d interface{}) error {
			undefineCalls++
			return errors.New("boom")
		},
		managedSaveRemoveFn: func(d interface{}) error {
			removeCalls++
			return nil
		},
	}
	ext := &external{client: mock, logger: logging.NewNopLogger()}

	err := ext.undefineDomain(&libvirt.Domain{}, "test-domain")
	if err == nil {
		t.Fatal("undefineDomain should fail on non-managed-save error")
	}
	if removeCalls != 0 {
		t.Errorf("managed save remove should not be called, got %d calls", removeCalls)
	}
	if undefineCalls != 1 {
		t.Errorf("undefine calls = %d, want 1", undefineCalls)
	}
}

func TestUndefineDomainManagedSaveRemoveFailure(t *testing.T) {
	mock := &mockDomainClient{
		undefineFn: func(d interface{}) error {
			return managedSaveErr()
		},
		managedSaveRemoveFn: func(d interface{}) error {
			return errors.New("cannot drop save image")
		},
	}
	ext := &external{client: mock, logger: logging.NewNopLogger()}

	err := ext.undefineDomain(&libvirt.Domain{}, "test-domain")
	if err == nil || !strings.Contains(err.Error(), "cannot remove managed save image") {
		t.Fatalf("err = %v, want wrapped managed save remove failure", err)
	}
}
