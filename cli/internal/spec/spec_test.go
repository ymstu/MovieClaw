package spec

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"
	"testing"
)

// TestHashMatchesFrozenContract 是整个偏斜检测机制的前提。
//
// CLI 与服务端对同一份 spec 必须算出同一个指纹，否则 CLI 会永远认为「服务端
// spec 变了」，每次调用都白拉一遍 /spec。服务端以
// server/contracts/openapi.json 为冻结事实源，CLI 内嵌的 data/spec.json
// 必须与它逐字一致。
func TestHashMatchesFrozenContract(t *testing.T) {
	embedded, err := os.ReadFile("data/spec.json")
	if err != nil {
		t.Fatalf("读取内嵌基线 spec 失败：%v", err)
	}
	frozen, err := os.ReadFile("../../../server/contracts/openapi.json")
	if err != nil {
		t.Fatalf("读取冻结 spec 失败：%v", err)
	}
	if !bytes.Equal(embedded, frozen) {
		t.Fatal("内嵌基线 spec 与 server/contracts/openapi.json 不一致，请运行 scripts/export-spec.sh")
	}

	doc, err := LoadBaseline()
	if err != nil {
		t.Fatalf("装载基线 spec 失败：%v", err)
	}
	got, err := Hash(doc)
	if err != nil {
		t.Fatalf("计算指纹失败：%v", err)
	}
	canonical := strings.TrimSuffix(string(frozen), "\n")
	sum := sha256.Sum256([]byte(canonical))
	want := hex.EncodeToString(sum[:])[:16]
	if got != want {
		t.Fatalf("指纹与冻结契约不一致：\n  CLI      = %s\n  服务端   = %s", got, want)
	}
}

func TestLoadBaselineHasPaths(t *testing.T) {
	doc, err := LoadBaseline()
	if err != nil {
		t.Fatalf("装载基线失败：%v", err)
	}
	paths, ok := doc["paths"].(map[string]any)
	if !ok || len(paths) == 0 {
		t.Fatal("基线 spec 里没有 paths")
	}
}

func TestSpecFileOverrideWins(t *testing.T) {
	// 镜像内靠这条：服务端现场导出的 spec 覆盖内嵌基线，保证与代码严格同版
	tmp := t.TempDir() + "/override.json"
	if err := os.WriteFile(tmp, []byte(`{"paths":{"/x":{"get":{"operationId":"x.y"}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvSpecFile, tmp)
	doc, err := LoadBaseline()
	if err != nil {
		t.Fatalf("装载覆盖文件失败：%v", err)
	}
	paths := doc["paths"].(map[string]any)
	if len(paths) != 1 {
		t.Fatalf("读到的不是覆盖文件，paths 数量 = %d", len(paths))
	}
}

func TestMissingOverrideFileIsActionable(t *testing.T) {
	t.Setenv(EnvSpecFile, "/nonexistent/spec.json")
	_, err := LoadBaseline()
	if err == nil {
		t.Fatal("覆盖文件不存在时应当报错")
	}
	if !strings.Contains(err.Error(), "读不到") {
		t.Fatalf("错误信息不够可操作：%v", err)
	}
}
