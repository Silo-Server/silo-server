package api

import "github.com/Silo-Server/silo-server/internal/nodecontrol"

// proxyArtifactAuthority is the authority of POST
// self/proxy/artifact-missing: a proxy's report that a download artifact is
// gone from its origin node. This server serves none yet, so the route
// answers 501.
func (d Dependencies) proxyArtifactAuthority() nodecontrol.ProxyArtifactAuthority {
	return nil
}

// proxyBudgetAuthority is the authority of POST self/proxy/download-budget:
// a proxy's lease of download bytes from the budgets every server shares.
// This server serves none yet, so the route answers 501.
func (d Dependencies) proxyBudgetAuthority() nodecontrol.ProxyBudgetAuthority {
	return nil
}
