package main

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"

	"linewise/internal/agent"
	"linewise/internal/version"
)

// 程序文件布局（升级用）：
//
//	<目录>/linewise-agent-<版本>-<系统>-<架构>[.exe]  每个版本一个文件，名字和 GitHub Release 上的一样
//	<目录>/linewise-agent[.exe]                       固定入口：软链，指向当前版本；服务登记的是它
//	<目录>/linewise-data/                             配置、缓冲、日志，各版本共用
//
// 换版本只改软链，新版起不来就指回上一个版本；目录里只留当前和上一个版本。
// 新程序和服务现在用的程序不在同一个目录时，先问用户，把旧程序和数据搬到新程序的目录（搬了不搬回）。

var releasesURL = "https://github.com/ozhiwei/linewise-agent/releases" // 同 web/install.js 的 RELEASES；测试里换成本地假服务

func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

func entryName() string { return "linewise-agent" + exeSuffix() }

func releaseName(ver string) string {
	return "linewise-agent-" + ver + "-" + runtime.GOOS + "-" + runtime.GOARCH + exeSuffix()
}

// realPath 顺着软链找到真正的文件，返回绝对路径。
func realPath(p string) (string, error) {
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", err
	}
	return filepath.Abs(r)
}

func selfPath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return realPath(exe)
}

// sameFile：a、b 是同一个文件或目录（Windows 上不分大小写、不管软链）。
func sameFile(a, b string) bool {
	fa, err1 := os.Stat(a)
	fb, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(fa, fb)
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

// programVersion 问程序文件自己的版本（linewise-agent -version），问不出来返回空。
func programVersion(p string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, p, "-version").Output()
	v := strings.TrimSpace(string(out))
	if err != nil || v == "" || strings.ContainsAny(v, " \t\r\n/\\") {
		return ""
	}
	return v
}

// freeName 返回目录里还没被占用的文件名：name 被占了就在扩展名前加 -2、-3……
func freeName(dir, name string) string {
	ext := filepath.Ext(name)
	if ext != ".exe" {
		ext = ""
	}
	base := strings.TrimSuffix(name, ext)
	p := filepath.Join(dir, name)
	for i := 2; exists(p); i++ {
		p = filepath.Join(dir, base+"-"+strconv.Itoa(i)+ext)
	}
	return p
}

// checkLink 在目录里试建一个软链：建不了（FAT32、exFAT 磁盘，或没有权限）就报错，什么都不改。
func checkLink(dir string) error {
	tmp := filepath.Join(dir, ".linewise-link-test")
	os.Remove(tmp)
	err := os.Symlink(entryName(), tmp)
	os.Remove(tmp)
	if err == nil {
		return nil
	}
	if runtime.GOOS == "windows" {
		return fmt.Errorf("%s: %w", agent.Tr("这个文件夹建不了软链（FAT32、exFAT 磁盘不支持），请把程序放到 NTFS 磁盘上再试", "cannot create a symbolic link in this folder (FAT32/exFAT drives do not support it); move the program to an NTFS drive and retry"), err)
	}
	return fmt.Errorf("%s: %w", agent.Tr("这个目录建不了软链", "cannot create a symbolic link in this directory"), err)
}

// link 让入口软链指向同目录的 target（相对路径，整个目录挪走也不断）。
func link(entry, target string) error {
	tmp := entry + ".new"
	os.Remove(tmp)
	if err := os.Symlink(filepath.Base(target), tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, entry); err != nil {
		os.Remove(entry)
		if err := os.Rename(tmp, entry); err != nil {
			os.Remove(tmp)
			return err
		}
	}
	return nil
}

// vacateEntry：入口位置上是真文件（老版本装的服务、或程序本身就叫这个名字）时改成带版本号的名字（ver 为空就问它自己），
// 返回改名后的路径；入口是软链或不存在时返回空。
func vacateEntry(entry, ver string) (string, error) {
	fi, err := os.Lstat(entry)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 {
		return "", nil
	}
	if ver == "" {
		ver = programVersion(entry)
	}
	dst := freeName(filepath.Dir(entry), releaseName(cmp.Or(ver, "old")))
	if err := os.Rename(entry, dst); err != nil {
		return "", fmt.Errorf("%s: %w", agent.Tr("给原来的程序改名失败", "failed to rename the existing program"), err)
	}
	return dst, nil
}

// prepareEntry 是装服务前的准备：建好入口软链指向当前程序，返回入口路径（服务登记它）。
func prepareEntry() (string, error) {
	self, err := selfPath()
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(self)
	if err := checkLink(dir); err != nil {
		return "", err
	}
	entry := filepath.Join(dir, entryName())
	if !isLink(entry) && sameFile(entry, self) {
		if self, err = vacateEntry(entry, version.Version); err != nil {
			return "", err
		}
	} else if _, err := vacateEntry(entry, ""); err != nil {
		return "", err
	}
	return entry, link(entry, self)
}

func dataDirIn(dir string) string { return filepath.Join(dir, "linewise-data") }

// switchPlan 是“把服务换成另一个程序文件”要做的事。
type switchPlan struct {
	newExe, newVer string // 要换上的程序（真实路径）和版本
	oldExe, oldVer string // 服务现在跑的程序（真实路径，找不到为空）和版本
	oldDir         string // 服务现在跑的程序所在目录
	dir            string // 新程序所在目录：入口软链、数据目录都在这里
	move           bool   // 不在同一个目录：要把旧程序和数据搬过来
}

// planSwitch 比较服务登记的程序和 newExe：是同一个文件时返回 false（不用换）。
func planSwitch(newExe, newVer string) (switchPlan, bool, error) {
	reg, err := serviceProgram()
	if err != nil {
		return switchPlan{}, false, err
	}
	p := switchPlan{newExe: newExe, newVer: newVer, dir: filepath.Dir(newExe), oldDir: filepath.Dir(reg)}
	if old, err := realPath(reg); err == nil {
		if sameFile(old, newExe) {
			return p, false, nil
		}
		p.oldExe, p.oldDir = old, filepath.Dir(old)
		p.oldVer = programVersion(old)
	}
	p.move = !sameFile(p.oldDir, p.dir)
	return p, true, nil
}

func (p switchPlan) fromTo() string {
	from, to := cmp.Or(p.oldVer, agent.Tr("旧版", "old version")), cmp.Or(p.newVer, "?")
	return from + " → " + to
}

// confirmMove 问用户要不要把旧程序和数据搬到新程序的目录，默认 Y；没有终端（脚本里执行）时按 Y。
func confirmMove(p switchPlan, in *bufio.Reader) bool {
	if agent.IsEnglish() {
		fmt.Printf("The service currently runs the program in %s.\nMove the old program and its data (config, unsent results, logs) to %s? It will not be moved back. [Y/n]: ", p.oldDir, p.dir)
	} else {
		fmt.Printf("服务现在用的是 %s 里的程序。\n要把旧程序和它的数据（配置、没传完的数据、日志）搬到 %s 吗？搬过去就不再搬回。[Y/n]：", p.oldDir, p.dir)
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Println("Y")
		return true
	}
	s, _ := in.ReadString('\n')
	s = strings.TrimSpace(s)
	return s == "" || strings.EqualFold(s, "y") || strings.EqualFold(s, "yes")
}

// errNotMoved：用户不搬数据，什么都没改。
func errNotMoved() error {
	return errors.New(agent.Tr("没有改动：不搬数据的话新程序那边没有 token，没传完的数据也会留在旧目录。要换就重新执行并选 Y",
		"nothing changed: without moving the data, the new program has no token and unsent results stay behind; rerun and answer Y to switch"))
}

// moveIn 把旧目录的数据和旧程序搬到新程序目录（新目录里原有的数据目录改名留作备份），返回旧程序搬过来后的路径。
func moveIn(p switchPlan) (string, error) {
	src, dst := dataDirIn(p.oldDir), dataDirIn(p.dir)
	if exists(src) {
		if exists(dst) {
			if err := os.Rename(dst, dst+".bak-"+time.Now().Format("20060102-150405")); err != nil {
				return "", err
			}
		}
		if err := movePath(src, dst); err != nil {
			return "", fmt.Errorf("%s: %w", agent.Tr("搬数据目录失败", "failed to move the data directory"), err)
		}
	}
	if p.oldExe == "" {
		return "", nil
	}
	moved := freeName(p.dir, releaseName(cmp.Or(p.oldVer, "old")))
	if err := movePath(p.oldExe, moved); err != nil {
		return "", fmt.Errorf("%s: %w", agent.Tr("搬旧程序失败", "failed to move the old program"), err)
	}
	if fi, err := os.Lstat(filepath.Join(p.oldDir, entryName())); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		os.Remove(filepath.Join(p.oldDir, entryName())) // 旧目录里的入口软链已经指空了
	}
	return moved, nil
}

// movePath 搬文件或目录：先改名，跨磁盘改名不了就复制再删掉原来的。
func movePath(src, dst string) error {
	if os.Rename(src, dst) == nil {
		return nil
	}
	if err := copyTree(src, dst); err != nil {
		os.RemoveAll(dst)
		return err
	}
	return os.RemoveAll(src)
}

func copyTree(src, dst string) error {
	return filepath.Walk(src, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		to := filepath.Join(dst, rel)
		if fi.IsDir() {
			return os.MkdirAll(to, fi.Mode().Perm()|0o700)
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, fi.Mode().Perm())
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			out.Close()
			return err
		}
		return out.Close()
	})
}

// switchService 按 p 把服务换成新程序：停服务 →（不同目录时）搬旧程序和数据 → prepare（如写配置，可为空）→
// 入口软链指向新程序、服务登记入口 → 启动。新版 15 秒内没起来就把软链指回旧程序再启动，返回错误。
// 成功后目录里只留新旧两个版本，返回新版启动后的状态。
func switchService(p switchPlan, prepare func() error) (agent.Status, error) {
	if err := checkLink(p.dir); err != nil {
		return agent.Status{}, err
	}
	if err := stopService(); err != nil {
		return agent.Status{}, err
	}
	var err error
	if p.move {
		p.oldExe, err = moveIn(p)
	}
	entry := filepath.Join(p.dir, entryName())
	switch {
	case err != nil:
	case sameFile(entry, p.newExe) && !isLink(entry):
		p.newExe, err = vacateEntry(entry, p.newVer)
	case p.oldExe != "" && sameFile(entry, p.oldExe) && !isLink(entry):
		p.oldExe, err = vacateEntry(entry, p.oldVer)
	default:
		_, err = vacateEntry(entry, "")
	}
	if err == nil && prepare != nil {
		err = prepare()
	}
	if err == nil {
		err = link(entry, p.newExe)
	}
	if err == nil {
		err = registerService(entry, dataDirIn(p.dir))
	}
	if err != nil {
		if restartService() == nil { // 还没换过去：把服务照原样启动起来，不让它一直停着
			return agent.Status{}, fmt.Errorf("%w%s", err, agent.Tr("（服务照原样启动了）", " (the service was started as before)"))
		}
		return agent.Status{}, fmt.Errorf("%w%s", err, agent.Tr("（服务现在停着）", " (the service is stopped)"))
	}
	since := time.Now()
	spool := filepath.Join(dataDirIn(p.dir), "spool")
	err = restartService()
	st, ok := agent.Status{}, false
	if err == nil {
		st, ok = waitStarted(spool, since, 15*time.Second)
	}
	if ok {
		cleanVersions(p.dir, p.newExe, p.oldExe)
		return st, nil
	}
	why := agent.Tr("新版 15 秒内没有启动", "the new version did not start within 15s")
	if err != nil {
		why = err.Error()
	}
	logPath := filepath.Join(dataDirIn(p.dir), "linewise.log")
	if p.oldExe == "" {
		return agent.Status{}, fmt.Errorf("%s%s%s", why, agent.Tr("，原因看日志：", "; check log: "), logPath)
	}
	if err := link(entry, p.oldExe); err != nil {
		return agent.Status{}, fmt.Errorf("%s; %s: %w", why, agent.Tr("退回旧版也失败了", "rolling back also failed"), err)
	}
	if err := restartService(); err != nil {
		return agent.Status{}, fmt.Errorf("%s; %s: %w", why, agent.Tr("退回旧版后启动失败", "rolled back but failed to start"), err)
	}
	return agent.Status{}, fmt.Errorf("%s%s%s%s%s", why, agent.Tr("，已退回 ", "; rolled back to "), cmp.Or(p.oldVer, agent.Tr("旧版", "the old version")),
		agent.Tr("。原因看日志：", ". Check log: "), logPath)
}

func isLink(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.Mode()&os.ModeSymlink != 0
}

// cleanVersions 删掉目录里别的版本文件，只留 keep（当前和上一个版本）。
func cleanVersions(dir string, keep ...string) {
	es, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	suffix := "-" + runtime.GOOS + "-" + runtime.GOARCH + exeSuffix()
	for _, e := range es {
		name := e.Name()
		if !e.Type().IsRegular() || !strings.HasPrefix(name, "linewise-agent-") || !strings.HasSuffix(name, suffix) {
			continue
		}
		p := filepath.Join(dir, name)
		kept := false
		for _, k := range keep {
			kept = kept || (k != "" && sameFile(p, k))
		}
		if !kept {
			os.Remove(p)
		}
	}
}

// ---- 从 GitHub 下载新版（linewise-agent upgrade、菜单里的“升级服务”）----

var httpClient = &http.Client{Timeout: 10 * time.Minute}

func httpGet(ctx context.Context, client *http.Client, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "linewise-agent/"+version.Version)
	return client.Do(req)
}

// latestRelease 问 GitHub 最新发布的版本号：releases/latest 会跳转到 releases/tag/<版本>。
func latestRelease(ctx context.Context) (string, error) {
	c := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := httpGet(ctx, c, releasesURL+"/latest")
	if err != nil {
		return "", fmt.Errorf("%s: %w", agent.Tr("连不上 GitHub", "cannot reach GitHub"), err)
	}
	resp.Body.Close()
	loc := resp.Header.Get("Location")
	v := path.Base(loc)
	if !strings.Contains(loc, "/releases/tag/") || parseSemver(v) == nil {
		return "", fmt.Errorf("%s（HTTP %d %s）", agent.Tr("查不到 GitHub 上的最新版本", "cannot find the latest version on GitHub"), resp.StatusCode, loc)
	}
	return v, nil
}

// parseSemver 解析 vX.Y.Z，不是这个格式返回 nil。
func parseSemver(v string) []int {
	f := strings.Split(strings.TrimPrefix(v, "v"), ".")
	if !strings.HasPrefix(v, "v") || len(f) != 3 {
		return nil
	}
	n := make([]int, 3)
	for i, s := range f {
		x, err := strconv.Atoi(s)
		if err != nil || x < 0 || s != strconv.Itoa(x) {
			return nil
		}
		n[i] = x
	}
	return n
}

// newer：latest 比 cur 新；cur 不是 vX.Y.Z（开发构建、问不出版本）时也算新。
func newer(latest, cur string) bool {
	l, c := parseSemver(latest), parseSemver(cur)
	if l == nil {
		return false
	}
	if c == nil {
		return true
	}
	for i := range l {
		if l[i] != c[i] {
			return l[i] > c[i]
		}
	}
	return false
}

// download 把 ver 版本的程序下载到 dir（名字同 Release），核对 sha256，返回文件路径。
func download(ctx context.Context, dir, ver string) (string, error) {
	name := releaseName(ver)
	base := releasesURL + "/download/" + ver + "/"
	want, err := releaseSum(ctx, base+"linewise-agent-"+ver+".sha256", name)
	if err != nil {
		return "", err
	}
	resp, err := httpGet(ctx, httpClient, base+name)
	if err != nil {
		return "", fmt.Errorf("%s: %w", agent.Tr("下载失败", "download failed"), err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("%s: HTTP %d %s", agent.Tr("下载失败", "download failed"), resp.StatusCode, base+name)
	}
	dst := filepath.Join(dir, name)
	tmp := dst + ".part"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, h), resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && hex.EncodeToString(h.Sum(nil)) != want {
		err = errors.New(agent.Tr("下载的文件 sha256 对不上，可能下载不完整", "sha256 mismatch; the download may be incomplete"))
	}
	if err == nil {
		err = os.Rename(tmp, dst)
	}
	if err != nil {
		os.Remove(tmp)
		return "", fmt.Errorf("%s: %w", agent.Tr("下载失败", "download failed"), err)
	}
	return dst, nil
}

// releaseSum 从 sha256sum 格式的校验文件里找出 name 的 sha256。
func releaseSum(ctx context.Context, url, name string) (string, error) {
	resp, err := httpGet(ctx, httpClient, url)
	if err != nil {
		return "", fmt.Errorf("%s: %w", agent.Tr("下载校验文件失败", "failed to download checksums"), err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("%s: HTTP %d %s", agent.Tr("下载校验文件失败", "failed to download checksums"), resp.StatusCode, url)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	for _, l := range strings.Split(string(b), "\n") {
		if f := strings.Fields(l); len(f) == 2 && strings.TrimPrefix(f[1], "*") == name {
			return strings.ToLower(f[0]), nil
		}
	}
	return "", fmt.Errorf("%s: %s（%s/%s）", agent.Tr("这个版本没有适合本机的程序", "no build for this system in that release"), name, runtime.GOOS, runtime.GOARCH)
}

// upgradeService 是 linewise-agent upgrade 和菜单里的“升级服务”：GitHub 上有更新的版本就下载到服务程序的目录、把服务换成它。
func upgradeService(ctx context.Context) error {
	reg, err := serviceProgram()
	if err != nil {
		return err
	}
	cur, err := realPath(reg)
	if err != nil {
		return fmt.Errorf("%s %s: %w", agent.Tr("找不到服务登记的程序", "cannot find the service program"), reg, err)
	}
	curVer := version.Version
	if self, _ := selfPath(); !sameFile(self, cur) {
		curVer = programVersion(cur)
	}
	fmt.Println(agent.Tr("查最新版本……", "Checking for the latest version..."))
	latest, err := latestRelease(ctx)
	if err != nil {
		return err
	}
	if !newer(latest, curVer) {
		fmt.Println(green(agent.Tr("✓ 已是最新版本 ", "✓ Already on the latest version ") + cmp.Or(curVer, latest)))
		return nil
	}
	dir := filepath.Dir(cur)
	if err := checkLink(dir); err != nil {
		return err
	}
	fmt.Println(agent.Tr("下载 ", "Downloading ") + latest + "……")
	newExe, err := download(ctx, dir, latest)
	if err != nil {
		return err
	}
	p := switchPlan{newExe: newExe, newVer: latest, oldExe: cur, oldVer: curVer, oldDir: dir, dir: dir}
	return finishSwitch(p, nil)
}

// finishSwitch 执行 switchService 并报告结果。
func finishSwitch(p switchPlan, prepare func() error) error {
	fmt.Println(agent.Tr("换版本：", "Switching: ") + p.fromTo())
	st, err := switchService(p, prepare)
	if err != nil {
		return fmt.Errorf("%s: %w", agent.Tr("升级失败", "upgrade failed"), err)
	}
	n := 0
	for _, c := range st.Targets {
		n += c
	}
	if agent.IsEnglish() {
		fmt.Printf("%s (%d targets)\n", green("✓ Service upgraded "+p.fromTo()+" and running"), n)
		fmt.Println("  Program and data are in " + p.dir + "; do not move this directory.")
	} else {
		fmt.Printf("%s（目标 %d 个）\n", green("✓ 服务已升级 "+p.fromTo()+" 并启动"), n)
		fmt.Println("  程序和数据都在 " + p.dir + "，不要挪动这个目录。")
	}
	return nil
}
