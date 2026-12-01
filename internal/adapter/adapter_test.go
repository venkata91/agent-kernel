package adapter

import "testing"

// An adapter refuses a run that asks for a model or a launch without
// built-in tools it can't give.
func TestCapsRefuses(t *testing.T) {
	judge := LaunchSpec{Model: "m", NoTools: true}
	for _, c := range []struct {
		spec LaunchSpec
		have Caps
		ok   bool
	}{
		{LaunchSpec{}, Caps{}, true},
		{judge, Caps{PickModel: true, NoBuiltinTools: true}, true},
		{judge, Caps{NoBuiltinTools: true}, false},
		{judge, Caps{PickModel: true}, false},
		{LaunchSpec{NoTools: true}, Caps{NoBuiltinTools: true}, true},
	} {
		if got := c.have.Refuses(c.spec); (got == "") != c.ok {
			t.Errorf("%+v %+v: %q", c.have, c.spec, got)
		}
	}
}
