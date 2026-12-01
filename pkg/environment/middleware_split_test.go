package environment

import "testing"

func TestDocMatchExactName(t *testing.T) {
	doc := "apiVersion: v1\nkind: Service\nmetadata: {name: redis-sentinel, namespace: x}"
	if docMatch(doc, "Service", "redis") {
		t.Error("redis 不应命中 redis-sentinel（子串匹配会误伤）")
	}
	if !docMatch(doc, "Service", "redis-sentinel") {
		t.Error("应命中 redis-sentinel")
	}
	if docMatch(doc, "Deployment", "redis-sentinel") {
		t.Error("kind 不同不应命中")
	}
}

func hasDoc(manifest, kind, name string) bool {
	for _, d := range splitDocs(manifest) {
		if docMatch(d, kind, name) {
			return true
		}
	}
	return false
}

// TestMiddlewareComponentSlices 组件切片必须覆盖整份中间件清单，且每个组件对象齐全。
func TestMiddlewareComponentSlices(t *testing.T) {
	manifest := middlewareManifests("pess-test")
	all := splitDocs(manifest)

	sum := 0
	for _, c := range middlewareComponents {
		got := selectDocs(manifest, c.Objects)
		if got == "" {
			t.Errorf("%s 切出来是空的", c.Key)
			continue
		}
		for _, r := range c.Objects {
			if !hasDoc(got, r[0], r[1]) {
				t.Errorf("%s 缺少 %s/%s", c.Key, r[0], r[1])
			}
		}
		sum += len(splitDocs(got))
	}
	if sum != len(all) {
		// 找出没被任何组件认领的对象，方便定位
		for _, d := range all {
			claimed := false
			for _, c := range middlewareComponents {
				for _, r := range c.Objects {
					if docMatch(d, r[0], r[1]) {
						claimed = true
					}
				}
			}
			if !claimed {
				t.Logf("未被组件认领的对象: %s", firstLines(d, 3))
			}
		}
		t.Errorf("组件切片对象数 %d != 中间件清单对象数 %d（拆分漏了对象）", sum, len(all))
	}
}

// TestStripDocMySQL 选 TiDB 时必须只去掉 mysql Cluster，其它对象留着。
func TestStripDocMySQL(t *testing.T) {
	manifest := middlewareManifests("pess-test")
	got := stripDoc(manifest, "Cluster", "mysql")
	if hasDoc(got, "Cluster", "mysql") {
		t.Error("mysql Cluster 应被去掉")
	}
	if !hasDoc(got, "Cluster", "kafka") {
		t.Error("kafka Cluster 不应被去掉")
	}
	if len(splitDocs(got)) != len(splitDocs(manifest))-1 {
		t.Error("只应少一个对象")
	}
}

func firstLines(s string, n int) string {
	lines := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			lines++
			if lines >= n {
				return s[:i]
			}
		}
	}
	return s
}
