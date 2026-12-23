package api

import (
	"errors"
	"fmt"
	"testing"
)

// Only KyDrive's own 403 with this code is a stopped organization.
func TestOrgNotActive(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{&Error{Status: 403, Kind: "org_not_active"}, true},
		{fmt.Errorf("w: %w", &Error{Status: 403, Kind: "org_not_active"}), true},
		{&Error{Status: 403, Code: "org_not_active"}, false},
		{&Error{Status: 403, Kind: "e2e_only"}, false},
		{&Error{Status: 401, Kind: "org_not_active"}, false},
		{errors.New("org_not_active"), false},
		{nil, false},
	} {
		if got := OrgNotActive(c.err); got != c.want {
			t.Errorf("%#v: %v", c.err, got)
		}
	}
}
