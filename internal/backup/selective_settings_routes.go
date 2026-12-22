package backup

import (
	"fmt"
	"slices"
	"strings"
)

// guardRoutes applies settingRoutes to plans: when a restore changes a
// service's address, each of its secrets must come from the backup too.
// One the backup does not have, or that this server cannot read, is cleared
// here rather than sent to the new address, and the service is turned off.
// The decision rests on the route as it is here, so when a restore writes
// any of a route's settings, every one of them is expected unchanged under
// the settings lock (settingsUnchanged); a setting the backup does not
// carry is added as a plan with no status, which nothing shows or writes.
func guardRoutes(plans []settingPlan, live func(key string) string) []settingPlan {
	index := map[string]int{}
	for i, p := range plans {
		index[p.preview.Key] = i
	}
	plan := func(key string) *settingPlan {
		if i, ok := index[key]; ok {
			return &plans[i]
		}
		rule, _ := classifySetting(key)
		plans = append(plans, settingPlan{page: rule.page, live: live(key),
			preview: PreviewSetting{Key: key, Class: rule.class, Masked: true}})
		index[key] = len(plans) - 1
		return &plans[len(plans)-1]
	}
	for _, r := range settingRoutes {
		if i, ok := index[r.endpoint]; !ok || plans[i].preview.Status != ItemDiffers {
			continue
		}
		cleared := false
		for _, key := range r.secrets {
			_, inBackup := index[key]
			p := plan(key)
			if inBackup && (p.preview.Status == ItemDiffers || p.preview.Status == ItemOnThisServer) {
				continue
			}
			if live(key) != "" {
				p.preview.Status, p.value, cleared = SettingCleared, "", true
			}
		}
		if cleared && r.enabled != "" && live(r.enabled) != settingOff {
			p := plan(r.enabled)
			p.preview.Masked = false
			p.preview.Status, p.value = SettingCleared, settingOff
			p.preview.BackupValue, p.preview.CurrentValue = settingOff, live(r.enabled)
		}
	}
	for _, r := range settingRoutes {
		if !slices.ContainsFunc(r.keys(), func(key string) bool { i, ok := index[key]; return ok && plans[i].writes() }) {
			continue
		}
		for _, key := range r.keys() {
			plan(key).expect = true
		}
	}
	return plans
}

// writes reports whether a restore writes the plan's setting.
func (p settingPlan) writes() bool {
	return p.preview.Status == ItemDiffers || p.preview.Status == SettingCleared
}

// settingCounts tallies a settings page's plans by status.
type settingCounts struct {
	differs, cleared, needsKey, stricter, unverified, environment int
	clearedKeys                                                   []string
	settings                                                      []ReportSetting
}

func (c *settingCounts) add(p settingPlan) {
	status := p.preview.Status
	switch status {
	case ItemDiffers:
		c.differs++
		status = SettingRestored
	case SettingCleared:
		c.cleared++
		c.clearedKeys = append(c.clearedKeys, p.preview.Key)
	case ItemNeedsAnotherKey:
		c.needsKey++
	case SettingKeptStricter:
		c.stricter++
	case SettingUnverifiedBackup:
		c.unverified++
	case SettingManagedByEnvironment:
		c.environment++
	default:
		return // the same here, or only compared under the lock
	}
	c.settings = append(c.settings, ReportSetting{Key: p.preview.Key, Status: status})
}

// reported lists by key each setting a restore of the page restored, cleared
// or left out.
func (c *settingCounts) reported() []ReportSetting {
	slices.SortFunc(c.settings, func(a, b ReportSetting) int { return strings.Compare(a.Key, b.Key) })
	return c.settings
}

// keptBack says why a page that writes nothing keeps back the settings that
// differ: the reason code, the first that applies in this order, and the
// sentence to show, which names every reason when several apply. Both are ""
// when nothing differs.
func (c *settingCounts) keptBack() (reason, message string) {
	switch {
	case c.needsKey > 0:
		reason, message = ReasonNeedsAnotherKey, "The settings that differ were encrypted with another SECRET_KEY."
	case c.stricter > 0:
		reason, message = ReasonKeptStricter, "Every setting that differs would widen access, so this server keeps its stricter current values."
	case c.unverified > 0:
		reason, message = ReasonUnverifiedBackup, msgUnverifiedServices
	case c.environment > 0:
		reason, message = ReasonManagedByEnvironment, "This server's environment sets the settings that differ, or part of their connection, so this server keeps its current values."
	}
	if notes := c.notes(); len(notes) > 1 {
		message = strings.Join(notes, " ")
	}
	return reason, message
}

// writes counts the settings a restore of the page writes.
func (c *settingCounts) writes() int { return c.differs + c.cleared }

// notes says what a restore of the page leaves out or clears, one sentence
// for each reason.
func (c *settingCounts) notes() []string {
	var notes []string
	switch {
	case c.needsKey == 1:
		notes = append(notes, "1 encrypted setting on this page was encrypted with another SECRET_KEY and is left out.")
	case c.needsKey > 1:
		notes = append(notes, fmt.Sprintf("%d encrypted settings on this page were encrypted with another SECRET_KEY and are left out.", c.needsKey))
	}
	if c.stricter > 0 {
		notes = append(notes, keptStricterNote(c.stricter))
	}
	if c.unverified > 0 {
		notes = append(notes, msgUnverifiedServices)
	}
	switch {
	case c.environment == 1:
		notes = append(notes, "1 setting on this page keeps its current value because this server's environment sets it, or part of its connection.")
	case c.environment > 1:
		notes = append(notes, fmt.Sprintf("%d settings on this page keep their current values because this server's environment sets them, or part of their connection.", c.environment))
	}
	if c.cleared > 0 {
		notes = append(notes, "A service's address changes without its credentials in the backup, so restoring clears "+
			strings.Join(c.clearedKeys, ", ")+" here (and turns the service off) until they are entered again.")
	}
	return notes
}

// msgUnverifiedServices says why settings that connect to outside services
// are left out of an unverified backup's restore.
const msgUnverifiedServices = "Settings that connect to outside services are not restored from a backup this server cannot verify."
