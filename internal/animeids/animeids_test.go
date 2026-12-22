package animeids

import (
	"net/http"
	"testing"
)

func TestRedirectsStayOnTheListHost(t *testing.T) {
	client := newClient()
	req, _ := http.NewRequest(http.MethodGet, "https://example.com/x", nil)
	if err := client.CheckRedirect(req, []*http.Request{{}}); err == nil {
		t.Fatal("followed a redirect off the list host")
	}
	req, _ = http.NewRequest(http.MethodGet, "https://"+sourceHost+"/x", nil)
	if err := client.CheckRedirect(req, []*http.Request{{}}); err != nil {
		t.Fatal(err)
	}
}
