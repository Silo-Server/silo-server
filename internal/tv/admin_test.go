package tv

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// TestAuthoredFieldBounds pins the bounds on what an administrator authors:
// one case per limit, each refused naming its field, beside the largest
// value that is accepted.
func TestAuthoredFieldBounds(t *testing.T) {
	for number, ok := range map[string]bool{
		"": true, "5": true, "5.1": true, "5-2": true, "0": true, "9999999999999999": true,
		"HD1": false, "5a": false, "-5": false, "+5": false, "5.": false, ".5": false, "5.1.2": false, "5 1": false, "\u0665": false,
	} {
		if err := ValidateChannelNumber(number); (err == nil) != ok {
			t.Errorf("number %q: %v, want accepted %t", number, err, ok)
		}
	}

	channel := func(change func(*Channel)) error {
		c := Channel{Name: strings.Repeat("n", MaxChannelNameLen), Number: strings.Repeat("1", MaxChannelNumberLen),
			Callsign: strings.Repeat("c", MaxChannelCallsignLen), ContentRating: strings.Repeat("r", MaxChannelRatingLen)}
		for i := range MaxChannelTags {
			c.Tags = append(c.Tags, strings.Repeat("t", MaxChannelTagLen-2)+string(rune('a'+i/10))+string(rune('a'+i%10)))
		}
		change(&c)
		return ValidateChannel(c)
	}
	collection := func(change func(*Collection)) error {
		c := Collection{Name: strings.Repeat("é", MaxCollectionNameLen), SortOrder: MaxSortOrder, ChannelOrder: ChannelOrderName}
		change(&c)
		return ValidateCollection(c)
	}
	rule := func(change func(*Rule)) error {
		r := Rule{Ordering: RuleOrderingAdded, Seed: MaxRuleSeed, AnchorAt: time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)}
		change(&r)
		return ValidateRule(r)
	}
	for name, c := range map[string]struct {
		err   error
		field string
	}{
		"channel at every limit":     {channel(func(*Channel) {}), ""},
		"channel with only a name":   {ValidateChannel(Channel{Name: "Movies"}), ""},
		"no name":                    {channel(func(c *Channel) { c.Name = "" }), "name"},
		"name too long":              {channel(func(c *Channel) { c.Name += "n" }), "name"},
		"name padded":                {channel(func(c *Channel) { c.Name = " Movies" }), "name"},
		"name with a line break":     {channel(func(c *Channel) { c.Name = "Mov\nies" }), "name"},
		"name not UTF-8":             {channel(func(c *Channel) { c.Name = "Mov\xffies" }), "name"},
		"number too long":            {channel(func(c *Channel) { c.Number += "1" }), "number"},
		"callsign too long":          {channel(func(c *Channel) { c.Callsign += "c" }), "callsign"},
		"rating too long":            {channel(func(c *Channel) { c.ContentRating += "r" }), "content_rating"},
		"too many tags":              {channel(func(c *Channel) { c.Tags = append(c.Tags, "extra") }), "tags"},
		"tag too long":               {channel(func(c *Channel) { c.Tags[0] = strings.Repeat("t", MaxChannelTagLen+1) }), "tags"},
		"empty tag":                  {channel(func(c *Channel) { c.Tags[0] = "" }), "tags"},
		"tag named twice":            {channel(func(c *Channel) { c.Tags[1] = c.Tags[0] }), "tags"},
		"collection at every limit":  {collection(func(*Collection) {}), ""},
		"collection order unset":     {collection(func(c *Collection) { c.ChannelOrder = ""; c.SortOrder = -MaxSortOrder }), ""},
		"collection without a name":  {collection(func(c *Collection) { c.Name = "" }), "name"},
		"collection name too long":   {collection(func(c *Collection) { c.Name += "é" }), "name"},
		"sort order too high":        {collection(func(c *Collection) { c.SortOrder++ }), "sort_order"},
		"sort order too low":         {collection(func(c *Collection) { c.SortOrder = -MaxSortOrder - 1 }), "sort_order"},
		"unknown channel order":      {collection(func(c *Collection) { c.ChannelOrder = "random" }), "channel_order"},
		"rule at every limit":        {rule(func(*Rule) {}), ""},
		"unknown ordering":           {rule(func(r *Rule) { r.Ordering = "random" }), "ordering"},
		"negative seed":              {rule(func(r *Rule) { r.Seed = -1 }), "seed"},
		"seed past a JSON number":    {rule(func(r *Rule) { r.Seed++ }), "seed"},
		"anchor before 1970":         {rule(func(r *Rule) { r.AnchorAt = time.Date(1969, 12, 31, 0, 0, 0, 0, time.UTC) }), "anchor_at"},
		"anchor with no time at all": {rule(func(r *Rule) { r.AnchorAt = time.Time{} }), "anchor_at"},
	} {
		field, refused := errors.AsType[*FieldError](c.err)
		switch {
		case c.field == "" && c.err != nil:
			t.Errorf("%s: refused: %v", name, c.err)
		case c.field != "" && (!refused || field.Field != c.field || !errors.Is(c.err, ErrInvalidInput)):
			t.Errorf("%s: %v; want refused at %s", name, c.err, c.field)
		}
	}
}
