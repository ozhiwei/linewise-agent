package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func write(t *testing.T, p, s string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(s), 0o755); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// 入口原来是真文件（老版本装的服务）时改成带版本号的名字，再建软链指向新版；同名被占时加序号不覆盖。
func TestVacateEntryAndLink(t *testing.T) {
	dir := t.TempDir()
	entry := filepath.Join(dir, entryName())
	write(t, entry, "old")
	write(t, filepath.Join(dir, releaseName("v0.1.0")), "taken")
	moved, err := vacateEntry(entry, "v0.1.0")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(moved) != "linewise-agent-v0.1.0-"+runtime.GOOS+"-"+runtime.GOARCH+"-2"+exeSuffix() || read(t, moved) != "old" {
		t.Fatalf("改名后 = %s", moved)
	}
	newExe := filepath.Join(dir, releaseName("v0.2.0"))
	write(t, newExe, "new")
	if err := link(entry, newExe); err != nil {
		t.Fatal(err)
	}
	if read(t, entry) != "new" || !isLink(entry) {
		t.Fatal("入口应是指向新版的软链")
	}
	if got, _ := vacateEntry(entry, ""); got != "" {
		t.Fatalf("入口是软链时不该改名，得到 %s", got)
	}
	if err := link(entry, moved); err != nil || read(t, entry) != "old" {
		t.Fatalf("软链应能改指回旧版: %v", err)
	}
	if err := checkLink(dir); err != nil {
		t.Fatal(err)
	}
}

// 只留当前和上一个版本：别的版本文件删掉，入口、数据目录、无关文件不动。
func TestCleanVersions(t *testing.T) {
	dir := t.TempDir()
	cur, prev, older := filepath.Join(dir, releaseName("v0.3.0")), filepath.Join(dir, releaseName("v0.2.0")), filepath.Join(dir, releaseName("v0.1.0"))
	for _, p := range []string{cur, prev, older, filepath.Join(dir, "notes.txt")} {
		write(t, p, p)
	}
	os.Mkdir(dataDirIn(dir), 0o755)
	link(filepath.Join(dir, entryName()), cur)
	cleanVersions(dir, cur, prev)
	for _, p := range []string{cur, prev, filepath.Join(dir, "notes.txt"), dataDirIn(dir), filepath.Join(dir, entryName())} {
		if !exists(p) {
			t.Errorf("%s 不该删", p)
		}
	}
	if exists(older) {
		t.Error("更早的版本应删掉")
	}
}

// 不同目录：数据目录和旧程序搬到新目录，新目录里原有的数据目录改名留作备份，旧目录的入口软链删掉。
func TestMoveIn(t *testing.T) {
	oldDir, newDir := t.TempDir(), t.TempDir()
	oldExe := filepath.Join(oldDir, releaseName("v0.1.0"))
	write(t, oldExe, "old")
	link(filepath.Join(oldDir, entryName()), oldExe)
	os.MkdirAll(filepath.Join(dataDirIn(oldDir), "spool"), 0o755)
	write(t, filepath.Join(dataDirIn(oldDir), "linewise.json"), `{"token":"t"}`)
	os.MkdirAll(dataDirIn(newDir), 0o755)
	write(t, filepath.Join(dataDirIn(newDir), "linewise.json"), `{"token":"trial"}`)

	moved, err := moveIn(switchPlan{oldExe: oldExe, oldVer: "v0.1.0", oldDir: oldDir, dir: newDir, move: true})
	if err != nil {
		t.Fatal(err)
	}
	if moved != filepath.Join(newDir, releaseName("v0.1.0")) || read(t, moved) != "old" {
		t.Fatalf("旧程序搬到 %s", moved)
	}
	if read(t, filepath.Join(dataDirIn(newDir), "linewise.json")) != `{"token":"t"}` || !exists(filepath.Join(dataDirIn(newDir), "spool")) {
		t.Fatal("数据目录应搬过来")
	}
	if exists(dataDirIn(oldDir)) || exists(oldExe) || exists(filepath.Join(oldDir, entryName())) {
		t.Fatal("旧目录里的程序、数据、入口应已搬走")
	}
	bak, _ := filepath.Glob(dataDirIn(newDir) + ".bak-*")
	if len(bak) != 1 || read(t, filepath.Join(bak[0], "linewise.json")) != `{"token":"trial"}` {
		t.Fatalf("新目录原有的数据目录应改名留作备份: %v", bak)
	}
	if err := copyTree(dataDirIn(newDir), filepath.Join(t.TempDir(), "copy")); err != nil {
		t.Fatalf("跨磁盘时用的复制: %v", err)
	}
}

func TestNewer(t *testing.T) {
	for _, c := range []struct {
		latest, cur string
		want        bool
	}{
		{"v0.2.0", "v0.1.0", true}, {"v0.2.0", "v0.2.0", false}, {"v0.2.0", "v0.10.0", false},
		{"v0.2.0", "dev", true}, {"v0.2.0", "", true}, {"bad", "v0.1.0", false},
	} {
		if got := newer(c.latest, c.cur); got != c.want {
			t.Errorf("newer(%q, %q) = %v", c.latest, c.cur, got)
		}
	}
}

// 下载：查最新版（跟着 releases/latest 的跳转）→ 按校验文件核对 sha256 → 存成 Release 上的名字；对不上就不留文件。
func TestLatestAndDownload(t *testing.T) {
	body := "program-bytes"
	sum := sha256.Sum256([]byte(body))
	good := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest":
			http.Redirect(w, r, "/releases/tag/v0.3.0", http.StatusFound)
		case "/releases/download/v0.3.0/linewise-agent-v0.3.0.sha256":
			h := hex.EncodeToString(sum[:])
			if !good {
				h = "00"
			}
			w.Write([]byte(h + "  " + releaseName("v0.3.0") + "\n"))
		case "/releases/download/v0.3.0/" + releaseName("v0.3.0"):
			w.Write([]byte(body))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	old := releasesURL
	releasesURL = srv.URL + "/releases"
	defer func() { releasesURL = old }()

	ctx := context.Background()
	v, err := latestRelease(ctx)
	if err != nil || v != "v0.3.0" {
		t.Fatalf("latestRelease = %q, %v", v, err)
	}
	dir := t.TempDir()
	p, err := download(ctx, dir, v)
	if err != nil || filepath.Base(p) != releaseName("v0.3.0") || read(t, p) != body {
		t.Fatalf("download = %s, %v", p, err)
	}
	good = false
	dir2 := t.TempDir()
	if _, err := download(ctx, dir2, v); err == nil {
		t.Fatal("sha256 对不上应报错")
	}
	if es, _ := os.ReadDir(dir2); len(es) != 0 {
		t.Fatalf("校验失败不该留文件: %v", es)
	}
}
