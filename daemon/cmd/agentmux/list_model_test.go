package main

import "testing"

func TestListModelLabel(t *testing.T) {
	for _, c := range []struct {
		row  listRow
		want string
	}{
		{listRow{Model: "mdl-pinned", RunningModel: "mdl-alpha"}, "mdl-pinned"},
		{listRow{RunningModel: "mdl-alpha", RunningEffort: "high"}, "mdl-alpha (high)"},
		{listRow{RunningModel: "mdl-alpha"}, "mdl-alpha"},
		{listRow{}, ""},
	} {
		if got := c.row.modelLabel(); got != c.want {
			t.Errorf("%+v: got %q, want %q", c.row, got, c.want)
		}
	}
}
