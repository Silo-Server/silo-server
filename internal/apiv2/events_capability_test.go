package apiv2

func eventsCapabilityFixtureCases() []fixtureCase {
	return []fixtureCase{{name: "events_capabilities", operationID: "getEventsCapabilities", method: "GET", path: Prefix + "/events/capabilities", headers: bearer(memberToken), status: 200, schema: "#/components/schemas/EventsCapabilities", assertHeaders: []string{"Content-Type", "Cache-Control"}, scenario: "An authenticated account reads shared realtime subscription limits without requiring an active profile."}}
}
