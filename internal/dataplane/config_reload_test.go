package dataplane

import (
	"os"
	"path/filepath"
	"testing"
)

// TestResolveConfigPath 路径解析口径（原 configWatcher 回退逻辑随迁）：
// 显式路径优先、缺失按序回退常见相对路径、均不存在返回空。回退依赖进程
// CWD，用 t.Chdir 隔离（子测试顺序执行，不并行）。
func TestResolveConfigPath(t *testing.T) {
	explicit := filepath.Join(t.TempDir(), "custom.yaml")
	if err := os.WriteFile(explicit, []byte("x: 1\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if got := resolveConfigPath(explicit); got != explicit {
		t.Fatalf("explicit path = %q, want %q", got, explicit)
	}

	t.Run("default path when exists", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "config"), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "config", "gateway.yaml"), []byte("x: 1\n"), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		t.Chdir(dir)
		if got := resolveConfigPath(""); got != "config/gateway.yaml" {
			t.Fatalf("empty configPath = %q, want config/gateway.yaml", got)
		}
	})

	t.Run("first existing alt wins", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "config"), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "config", "gateway.yaml"), []byte("x: 1\n"), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		t.Chdir(filepath.Join(dir, "sub"))
		if got := resolveConfigPath("missing.yaml"); got != "../config/gateway.yaml" {
			t.Fatalf("fallback = %q, want ../config/gateway.yaml", got)
		}
	})

	t.Run("empty when nothing exists", func(t *testing.T) {
		t.Chdir(t.TempDir()) // 空目录：显式/默认/回退路径均不存在
		if got := resolveConfigPath("missing.yaml"); got != "" {
			t.Fatalf("unresolvable = %q, want empty", got)
		}
	})
}

// TestStartConfigReloadWiring 热更接线（循环机制与单轮语义由 util/uconfig/
// reload 单测覆盖，这里只验接线）：路径可解析 → 组件构造并启动；路径缺失 →
// 只告警不起循环；BeginClose 同步停循环且幂等（reloader 为 nil 的分支不 panic）。
func TestStartConfigReloadWiring(t *testing.T) {
	gw := newTestEngine(minimalConfig())
	gw.startConfigReload()
	if gw.reloader == nil {
		t.Fatal("reloader should start: repo config/gateway.yaml is resolvable from package dir")
	}
	gw.BeginClose()
	gw.BeginClose() // closeOnce 幂等：二次调用不得重复关闭或重复 Destroy

	t.Run("missing config file skips start", func(t *testing.T) {
		t.Chdir(t.TempDir())
		gw := newTestEngine(minimalConfig())
		gw.startConfigReload()
		if gw.reloader != nil {
			t.Fatal("reloader must not start when config file unresolvable")
		}
		gw.BeginClose() // reloader 为 nil：Destroy 分支必须安全
	})
}
