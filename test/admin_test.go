//go:build e2e

package test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestAdmin(t *testing.T) {
	s := start(t)
	call := func(gateway int, key, method, path, body string) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest(method, "http://"+s.address[gateway]+"/admin/"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		var out map[string]any
		json.Unmarshal(data, &out)
		return resp.StatusCode, out
	}
	want := func(code int, method, path, body string) map[string]any {
		t.Helper()
		got, out := call(0, adminKey, method, path, body)
		if got != code {
			t.Fatalf("%s %s: want %d, got %d %v", method, path, code, got, out)
		}
		return out
	}

	ann := want(200, "POST", "api/users", `{"name":"ann","budget_usd":5}`)["key"].(string)
	for _, key := range []string{"", ann, adminKey + "x"} {
		if code, _ := call(0, key, "GET", "api/users", ""); code != 401 {
			t.Errorf("key %q must not open the admin API, got %d", key, code)
		}
	}
	for _, path := range []string{"", "api/users"} {
		if code, _ := call(1, adminKey, "GET", path, ""); code != 404 {
			t.Errorf("a gateway without an admin key must not have %q, got %d", path, code)
		}
	}
	if code, _ := call(0, "", "GET", "", ""); code != 200 {
		t.Errorf("the page must load without a key, got %d", code)
	}
	want(409, "POST", "api/users", `{"name":"ann","budget_usd":9}`)
	for _, budget := range []string{"0", "-1", "2000000", `"x"`} {
		want(400, "POST", "api/users", `{"name":"bob","budget_usd":`+budget+`}`)
	}
	want(200, "PUT", "api/users/1/budget", `{"budget_usd":7.5}`)
	want(404, "PUT", "api/users/99/budget", `{"budget_usd":7.5}`)
	want(404, "POST", "api/users/99/keys", "")

	second := want(200, "POST", "api/users/1/keys", "")["key"].(string)
	want(200, "DELETE", "api/keys/"+second[:13], "")
	want(404, "DELETE", "api/keys/"+second[:13], "")
	if r := chat(s.address[1], second, false, 50); r.code != 401 {
		t.Errorf("a revoked key must not work, got %+v", r)
	}

	for range 60 {
		if r := chat(s.address[1], ann, false, 50); !r.complete {
			t.Fatalf("request failed: %+v", r)
		}
	}
	s.settled("ann")
	user := want(200, "GET", "api/users", "")["users"].([]any)[0].(map[string]any)
	if user["budget_usd"] != 7.5 || user["requests"] != 60.0 || user["spent_usd"].(float64) <= 0 || len(user["keys"].([]any)) != 2 {
		t.Errorf("wrong user: %v", user)
	}
	total := 0.0
	for _, x := range want(200, "GET", "api/overview", "")["totals"].([]any) {
		total += x.(map[string]any)["requests"].(float64)
	}
	if total != 60 {
		t.Errorf("the overview counts %v requests, want 60", total)
	}

	seen, before := map[string]bool{}, ""
	for page := range 2 {
		out := want(200, "GET", "api/requests?user=ann&status=ok&before="+before, "")
		for _, x := range out["requests"].([]any) {
			before = x.(map[string]any)["id"].(string)
			seen[before] = true
		}
		if out["more"] != (page == 0) {
			t.Errorf("page %d: more is %v", page, out["more"])
		}
	}
	if len(seen) != 60 {
		t.Errorf("two pages must show all 60 requests, got %d", len(seen))
	}
	if list := want(200, "GET", "api/requests?status=lost", "")["requests"]; list == nil || len(list.([]any)) != 0 {
		t.Errorf("want an empty list, got %v", list)
	}
}
