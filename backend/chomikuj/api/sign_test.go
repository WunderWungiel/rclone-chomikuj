package api

import "testing"

func TestSignVectors(t *testing.T) {
	for _, tc := range []struct {
		path, body, want string
	}{
		{"/api/v3/account/info", "", "22dbb80e516477793934fa0add1b8929"},
		{"/api/v3/account/login", `{"AccountName":"a","Password":"b"}`, "aad620459d9baab0e5541d1159fdb0a8"},
		{"/api/v3/folders?Parent=0&page=1", "", "0787e3152ed29acc0c0f94eb8e0c76f8"},
	} {
		if got := Sign(tc.path, []byte(tc.body)); got != tc.want {
			t.Errorf("Sign(%q,%q) = %s, want %s", tc.path, tc.body, got, tc.want)
		}
	}
}
