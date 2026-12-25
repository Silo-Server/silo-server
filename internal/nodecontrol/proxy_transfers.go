package nodecontrol

import "net/http"

const proxyDownloadTransfersDescription = "Take, renew or give back the slot of the account's download limits that a download the calling proxy sends must hold. download_token, the client's token as presented, takes it before the first byte; the account, client and file come from the token, which must be bound to the calling proxy. transfer_id renews it while the response is open, or gives it back with release. The answer gives the transfer and hold_ms, how long the proxy may send without renewing; an empty transfer_id means nothing limits the download any more. 409 concurrent_limit or period_limit with Retry-After: the account has no slot, and the proxy sends nothing more. 404 not_found: the transfer is gone, with the same effect. 403 invalid_token or wrong_proxy. 400: neither a token nor a transfer. 429: the proxy exceeded its download-budget request budget on this server. 501: this server serves no downloads. 503 is transient, and the proxy may go on sending until hold_ms has passed."

// HandleProxyDownloadTransfers serves POST
// /api/internal/nodes/self/proxy/download-transfers.
func (s *Server) HandleProxyDownloadTransfers(w http.ResponseWriter, r *http.Request) {
	id, ok := proxyCaller(w, r)
	if !ok {
		return
	}
	authority := s.opts.Proxy.Transfers
	if authority == nil {
		proxyRouteNotServed(w)
		return
	}
	var req DownloadTransferRequest
	if !decodeProxyRequest(w, r, &req) {
		return
	}
	if (req.DownloadToken == "") == (req.TransferID == "") || (req.Release != nil && req.TransferID == "") {
		http.Error(w, "a download_token or a transfer_id is required", http.StatusBadRequest)
		return
	}
	answer, err := authority.HoldDownloadTransfer(r.Context(), id, req)
	if err != nil {
		s.writeProxyAnswer(w, r, id, "download-transfers", nil, err)
		return
	}
	s.writeProxyAnswer(w, r, id, "download-transfers", answer, nil)
}
