package notify

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSend(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	d := &Discord{URL: func() string { return srv.URL }, UserID: "42"}
	if !d.Send("Title", "Body", Green, true) {
		t.Fatal("not accepted")
	}
	embed := got["embeds"].([]any)[0].(map[string]any)
	if got["content"] != "<@42>" || embed["title"] != "Title" || embed["color"].(float64) != Green {
		t.Fatal(got)
	}
	if d.Send("x", "y", Red, false); got["content"] != "" {
		t.Fatal("mention without asking")
	}
	if (&Discord{URL: func() string { return "" }}).Send("x", "y", Red, true) {
		t.Fatal("sent without a webhook")
	}
}
