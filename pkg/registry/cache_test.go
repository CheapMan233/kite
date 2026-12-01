package registry

import "testing"

func TestDropRepoFromCache(t *testing.T) {
	r := &Registry{reposCache: []RepoInfo{
		{Project: "pess", Name: "auth", Type: "image"},
		{Project: "pess", Name: "auth", Type: "chart"},
		{Project: "pess", Name: "administration/admin-cluster", Type: "image"},
	}}

	// 删 pess/auth：image 与 chart 两条都要摘掉
	if !r.dropRepoFromCache("pess", "auth") {
		t.Fatal("want true when cache exists")
	}
	if len(r.reposCache) != 1 {
		t.Fatalf("want 1 left, got %d: %+v", len(r.reposCache), r.reposCache)
	}
	if r.reposCache[0].Name != "administration/admin-cluster" {
		t.Fatalf("wrong survivor: %+v", r.reposCache[0])
	}

	// 嵌套仓库名（传入时带 project 前缀）也要能命中
	if !r.dropRepoFromCache("pess", "pess/administration/admin-cluster") {
		t.Fatal("want true for nested name")
	}
	if len(r.reposCache) != 0 {
		t.Fatalf("want empty, got %+v", r.reposCache)
	}
}

func TestDropRepoFromCacheNoCache(t *testing.T) {
	r := &Registry{}
	if r.dropRepoFromCache("pess", "auth") {
		t.Fatal("want false when there is no cache (caller should invalidate)")
	}
}
