package sourcestore

import (
	"strconv"
	"testing"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// TestListNumbersReadEveryWholeNumber pins what list order counts as a
// whole number: digits alone, as long as a channel number may be, so a
// number of ten digits or more is read like any other; and that past
// livetv.MaxListNumber no number is given.
func TestListNumbersReadEveryWholeNumber(t *testing.T) {
	for number, want := range map[string]bool{"7": true, "007": true, "1000000000": true, "9999999999999999": true,
		"+5": false, "-5": false, "5.1": false, "": false, "12345678901234567": false} {
		if _, whole := wholeNumber(number); whole != want {
			t.Errorf("%q whole %t, want %t", number, whole, want)
		}
	}
	l := numbersOf([]numberedChannel{
		{number: "1000000000", overridden: true},
		{number: "12", overridden: false},
		{number: "13", overridden: true},
	}, 1)
	if got := []string{l.take(), l.take()}; got[0] != "14" || got[1] != "15" {
		t.Errorf("numbers after 12 past a hand-set 13: %v", got)
	}
	near := numbersOf([]numberedChannel{{number: strconv.Itoa(livetv.MaxListNumber - 1)}}, 1)
	if got := []string{near.take(), near.take()}; got[0] != strconv.Itoa(livetv.MaxListNumber) || got[1] != "" {
		t.Errorf("numbers at the bound: %v; want the last and then none", got)
	}
}
