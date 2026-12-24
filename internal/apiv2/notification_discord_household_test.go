package apiv2

import (
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

func discordManagement(profiles []userstore.Profile) *handlers.DiscordNotificationsHandler {
	h := handlers.NewDiscordNotificationsHandler(nil, "")
	h.Stores = householdStores{profiles: profiles}
	return h
}
