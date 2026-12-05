package main

import "testing"

func TestValidAvatarPath(t *testing.T) {
	ws := "4f5aea5a-329e-402f-90a5-152e1fac78ff"
	for path, want := range map[string]bool{
		"/uploads/workspaces/" + ws + "/019e2e82-b566.webp": true,
		"/uploads/workspaces/" + ws + "/a/b.png":            true,
		"/uploads/workspaces/other/019e.webp":               false,
		"/uploads/workspaces/" + ws + "/../x.webp":          false,
		"/uploads/workspaces/" + ws + "/x.webp?y=1":         false,
		"/api/me": false,
		"https://example.invalid/uploads/workspaces/" + ws + "/x": false,
		"/uploads/workspaces/" + ws + "/":                         false,
	} {
		if got := validAvatarPath(path, ws); got != want {
			t.Errorf("validAvatarPath(%q) = %v, want %v", path, got, want)
		}
	}
	if validAvatarPath("/uploads/workspaces//x.webp", "") {
		t.Error("empty workspace must be rejected")
	}
}
