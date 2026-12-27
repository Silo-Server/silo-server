// Package cronspec parses the cron schedules admins enter. Use it instead of
// robfig/cron's own parsers: v3.0.1, its last release, panics on a time zone
// prefix with no space after it, such as "TZ=UTC".
package cronspec

import (
	"errors"
	"strings"

	"github.com/robfig/cron/v3"
)

const fiveFields = cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow

var (
	// FiveField accepts minute, hour, day of month, month and day of week,
	// with an optional TZ= or CRON_TZ= prefix naming the schedule's zone.
	FiveField = Parser{cron.NewParser(fiveFields)}
	// Standard also accepts descriptors such as @daily, like
	// cron.ParseStandard and the parser cron.New uses by default.
	Standard = Parser{cron.NewParser(fiveFields | cron.Descriptor)}
)

// Parser is a cron.ScheduleParser that returns an error where the wrapped
// parser would panic.
type Parser struct{ parser cron.Parser }

// Parse implements cron.ScheduleParser.
func (p Parser) Parse(spec string) (cron.Schedule, error) {
	zoned := strings.HasPrefix(spec, "TZ=") || strings.HasPrefix(spec, "CRON_TZ=")
	if zoned && !strings.Contains(spec, " ") {
		return nil, errors.New("a time zone prefix must be followed by a space and a schedule")
	}
	return p.parser.Parse(spec)
}
