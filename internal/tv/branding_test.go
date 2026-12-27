package tv

import (
	"errors"
	"testing"
)

// TestChannelColorIsOneOfTheFixedNames pins the color an administrator can
// give a channel: none, or one of ChannelColors exactly. A hex value, a CSS
// name outside the list and another spelling of a listed name are refused,
// naming the member, so no stored color can be one a client has no value
// for.
func TestChannelColorIsOneOfTheFixedNames(t *testing.T) {
	valid := func(color string) error { return ValidateChannel(Channel{Name: "Movies", Color: color}) }
	for _, color := range append([]string{""}, ChannelColors...) {
		if err := valid(color); err != nil {
			t.Errorf("color %q: %v, want it accepted", color, err)
		}
	}
	for _, color := range []string{"#ff0000", "ff0000", "rgb(255,0,0)", "black", "Red", " red", "red ", "transparent", "red\n"} {
		var field *FieldError
		if err := valid(color); !errors.As(err, &field) || field.Field != "color" {
			t.Errorf("color %q: %v, want it refused at color", color, err)
		}
	}
}
