package apiv2

func networkSignInDeps(sessions *fakeSessionService) Dependencies {
	deps := pilotDeps(nil, nil)
	deps.Sessions = sessions
	return deps
}
