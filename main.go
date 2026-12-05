// xopen —— 按类型分派的 open/xdg-open wrapper，SSH 会话里改走 kitty remote。
//
// 用法:
//
//	xopen <URL|文件|目录>
//	xopen -n <...>       # 只打印将要执行的命令，不执行
//
// 分流规则见 -h。
package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"unicode/utf8"
)

// ────────────────────────────── 可调配置 ──────────────────────────────

const (
	kittenScript   = "remote.py" // kitty 侧 remote kitten 的脚本名
	editorFallback = "nvim"
	extractHint    = "若为加密压缩包、多卷压缩包或损坏文件，请手动解压。"

	// 图片用 kitten icat 是唯一不能走 slim-kitten 的分支
	icat = "kitten"
)

// 按序探测，优先 slim-kitten
var remoteControlCandidates = []string{"slim-kitten", "kitten"}

// 只看环境变量判定 SSH
var sshVars = []string{"SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY"}

var (
	urlSchemeRe = regexp.MustCompile(
		`^(?:[A-Za-z][A-Za-z0-9+.\-]*://|(?:mailto|magnet|tel|data|news):)`,
	)
	bareDomainRe = regexp.MustCompile(
		`^(?:(?:[A-Za-z0-9_\-]+\.)+[A-Za-z]{2,}|(?:\d{1,3}\.){3}\d{1,3})` +
			`(?::\d+)?(?:[/?#]\S*)?$`,
	)
)

func extSet(spec string) map[string]struct{} {
	set := make(map[string]struct{})
	for _, e := range strings.Fields(spec) {
		set["."+e] = struct{}{}
	}
	return set
}

var (
	videoExts = extSet(
		"mp4 mkv webm mov avi flv wmv m4v mpg mpeg m2ts ts ogv 3gp rmvb vob",
	)
	audioExts = extSet("mp3 flac wav m4a aac ogg opus wma ape alac aiff mka mid")
	imageExts = extSet("jpg jpeg png gif webp bmp tif tiff avif heic ico jxl ppm pgm pbm")
	// .svg 故意不算图片：它走文本/默认分支（本地 xdg-open，SSH 里 nvim）
	textExts = extSet(
		"txt text md markdown rst org adoc tex bib log csv tsv json jsonc json5 yaml yml " +
			"toml ini cfg conf config env properties xml svg html htm xhtml css scss sass less " +
			"py pyi pyx rb php pl pm lua sh bash zsh fish ksh nu awk sed c h cc cpp cxx hpp hh " +
			"m mm rs go java kt kts scala groovy gradle cs fs vb swift dart zig d jl r ex exs " +
			"erl hrl hs ml mli clj cljs el vim nix cmake mk makefile dockerfile sql graphql " +
			"proto thrift asm s ld diff patch desktop service rules mod sum lock gitignore " +
			"editorconfig conf tmpl tpl j2 jinja sln csproj ipynb",
	)
)

type suffixKind struct {
	suffix string
	kind   string
}

// 按后缀长度降序匹配，复合后缀优先
var archiveSuffixes = func() []suffixKind {
	list := []suffixKind{
		{".zip", "zip"},
		{".7z", "7z"},
		{".rar", "rar"},
		{".tar", "tar"},
		{".tar.gz", "tar"},
		{".tgz", "tar"},
		{".tar.bz2", "tar"},
		{".tbz2", "tar"},
		{".tbz", "tar"},
		{".tar.xz", "tar"},
		{".txz", "tar"},
		{".tar.zst", "tar"},
		{".tzst", "tar"},
		{".tar.lz4", "tar"},
		{".gz", "gz"},
		{".bz2", "bz2"},
		{".xz", "xz"},
		{".zst", "zst"},
		{".lz4", "lz4"},
	}
	sort.SliceStable(list, func(i, j int) bool {
		return len(list[i].suffix) > len(list[j].suffix)
	})
	return list
}()

var singleDecompressors = map[string]string{
	"gz":  "gzip",
	"bz2": "bzip2",
	"xz":  "xz",
	"zst": "zstd",
	"lz4": "lz4",
}

type extractor struct {
	tool string
	tpl  []string
}

// 类别 -> [(工具, argv 模板)]，取第一个可用的
var extractors = map[string][]extractor{
	"tar": {
		{"tar", []string{"tar", "-xf", "{src}", "-C", "{dst}"}},
	},
	"zip": {
		{"unzip", []string{"unzip", "-q", "{src}", "-d", "{dst}"}},
		{"7z", []string{"7z", "x", "-y", "-bso0", "-bsp0", "-o{dst}", "{src}"}},
		{"bsdtar", []string{"bsdtar", "-xf", "{src}", "-C", "{dst}"}},
	},
	"7z": {
		{"7z", []string{"7z", "x", "-y", "-bso0", "-bsp0", "-o{dst}", "{src}"}},
		{"bsdtar", []string{"bsdtar", "-xf", "{src}", "-C", "{dst}"}},
	},
	"rar": {
		{"unrar", []string{"unrar", "x", "-y", "{src}", "{dst}/"}},
		{"7z", []string{"7z", "x", "-y", "-bso0", "-bsp0", "-o{dst}", "{src}"}},
		{"bsdtar", []string{"bsdtar", "-xf", "{src}", "-C", "{dst}"}},
	},
}

type plan struct {
	argv       []string
	stdoutPath string
	hasStdout  bool
	mkdirPath  string
	note       string
	hint       string
}

func (p plan) display() string {
	cmd := shellJoin(p.argv)
	if p.hasStdout {
		cmd += " > " + shellJoin([]string{p.stdoutPath})
	}
	return cmd
}

// ────────────────────────────── 小工具 ──────────────────────────────

func eprintf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, format, a...)
}

func has(tool string) bool {
	_, err := exec.LookPath(tool)
	return err == nil
}

func need(tool string) (string, error) {
	path, err := exec.LookPath(tool)
	if err != nil {
		return "", fmt.Errorf("命令不存在: %s", tool)
	}
	return path, nil
}

func inSSH() bool {
	for _, v := range sshVars {
		if os.Getenv(v) != "" {
			return true
		}
	}
	return false
}

// opener 返回本地桌面打开器：macOS 用 open，其余用 xdg-open。
func opener() string {
	if runtime.GOOS == "darwin" {
		return "open"
	}
	return "xdg-open"
}

func remoteCtl() (string, error) {
	for _, cand := range remoteControlCandidates {
		if path, err := exec.LookPath(cand); err == nil {
			return path, nil
		}
	}
	return "", fmt.Errorf(
		"SSH 会话里需要 %s，都没找到",
		strings.Join(remoteControlCandidates, " 或 "),
	)
}

func editorArgv() ([]string, error) {
	editor := os.Getenv("EDITOR")
	if editor == "" {
		editor = editorFallback
	}
	argv, err := splitCommand(editor)
	if err != nil {
		return nil, fmt.Errorf("无法解析 EDITOR=%q: %v", editor, err)
	}
	if len(argv) == 0 {
		argv = []string{editorFallback}
	}
	return argv, nil
}

func isURL(s string) bool {
	return urlSchemeRe.MatchString(s)
}

func looksLikeBareDomain(s string) bool {
	// 形如路径的（绝对 /、相对 ./ ../、家目录 ~）一律不当域名，路径就是路径；
	// 注意不能只看"含斜杠"，baidu.com/foo 这种域名带路径也要能用
	if strings.HasPrefix(s, "/") || strings.HasPrefix(s, ".") || strings.HasPrefix(s, "~") {
		return false
	}
	return bareDomainRe.MatchString(s)
}

func isTextual(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	chunk := make([]byte, 8192)
	n, err := io.ReadFull(f, chunk)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return false
	}
	chunk = chunk[:n]
	if bytes.IndexByte(chunk, 0) >= 0 {
		return false
	}
	return utf8.Valid(chunk)
}

// splitArchive 把 ('a.tar.gz') 拆成 ('a', 'tar')。
func splitArchive(name string) (stem, kind string, ok bool) {
	low := strings.ToLower(name)
	for _, sk := range archiveSuffixes {
		if strings.HasSuffix(low, sk.suffix) && len(low) > len(sk.suffix) {
			return name[:len(name)-len(sk.suffix)], sk.kind, true
		}
	}
	return "", "", false
}

func uniquePath(base string) (string, error) {
	exists := func(p string) bool {
		_, err := os.Stat(p)
		return err == nil
	}
	if !exists(base) {
		return base, nil
	}
	for i := 1; i < 1000; i++ {
		cand := fmt.Sprintf("%s-%d", base, i)
		if !exists(cand) {
			return cand, nil
		}
	}
	return "", fmt.Errorf("同名目录太多，无法为 %s 找到可用名字", base)
}

// ────────────────────────────── 分流 ──────────────────────────────

func buildPlan(target string, ssh bool) (plan, error) {
	if isURL(target) {
		return urlPlan(target, ssh)
	}

	if _, err := os.Stat(target); err != nil && looksLikeBareDomain(target) {
		return urlPlan("https://"+target, ssh)
	}

	src, err := resolvePath(target)
	if err != nil {
		return plan{}, fmt.Errorf("路径不存在，也不像 URL: %s", target)
	}
	info, err := os.Stat(src)
	if err != nil {
		return plan{}, fmt.Errorf("路径不存在，也不像 URL: %s", target)
	}

	if info.IsDir() {
		return dirPlan(src, ssh)
	}

	name := filepath.Base(src)
	ext := strings.ToLower(filepath.Ext(name))

	if stem, kind, ok := splitArchive(name); ok {
		if p, ok := archivePlan(src, stem, kind); ok {
			return p, nil
		}
		// 没有可用的解压命令：本地兜底 open/xdg-open，SSH 会话里直接报错
		tried := strings.Join(archiveTools(kind), "/")
		if ssh {
			return plan{}, fmt.Errorf("没有可用的解压命令（%s 都不存在），请手动解压: %s", tried, name)
		}
		op, err := need(opener())
		if err != nil {
			return plan{}, err
		}
		return plan{argv: []string{op, src}}, nil
	}

	if _, ok := videoExts[ext]; ok {
		return videoPlan(src, ssh)
	}
	if _, ok := audioExts[ext]; ok {
		return audioPlan(src, ssh)
	}
	if _, ok := imageExts[ext]; ok {
		return imagePlan(src, ssh)
	}
	if _, ok := textExts[ext]; ok || isTextual(src) {
		return textPlan(src, ssh)
	}

	// 未知二进制
	if ssh {
		return plan{}, fmt.Errorf("SSH 会话里不知道怎么打开这个二进制文件: %s（请手动处理）", name)
	}
	op, err := need(opener())
	if err != nil {
		return plan{}, err
	}
	return plan{argv: []string{op, src}}, nil
}

func urlPlan(url string, ssh bool) (plan, error) {
	if ssh {
		ctl, err := remoteCtl()
		if err != nil {
			return plan{}, err
		}
		return plan{argv: []string{ctl, "@", "action", "open_url", url}}, nil
	}
	op, err := need(opener())
	if err != nil {
		return plan{}, err
	}
	return plan{argv: []string{op, url}}, nil
}

func textPlan(path string, ssh bool) (plan, error) {
	if ssh {
		argv, err := editorArgv()
		if err != nil {
			return plan{}, err
		}
		return plan{argv: append(argv, path)}, nil
	}
	op, err := need(opener())
	if err != nil {
		return plan{}, err
	}
	return plan{argv: []string{op, path}}, nil
}

func videoPlan(path string, ssh bool) (plan, error) {
	if ssh {
		return kittenPlan("mpv_video", path)
	}
	mpv, err := need("mpv")
	if err != nil {
		return plan{}, err
	}
	return plan{argv: []string{mpv, "--no-terminal", path}}, nil
}

func audioPlan(path string, ssh bool) (plan, error) {
	if ssh {
		return kittenPlan("mpv_audio", path)
	}
	mpv, err := need("mpv")
	if err != nil {
		return plan{}, err
	}
	return plan{argv: []string{mpv, path}}, nil
}

func imagePlan(path string, ssh bool) (plan, error) {
	if ssh {
		if !has(icat) {
			return plan{}, fmt.Errorf("SSH 会话里显示图片需要 %s（slim-kitten 不支持 icat）", icat)
		}
		kitten, err := need(icat)
		if err != nil {
			return plan{}, err
		}
		return plan{argv: []string{kitten, "icat", path}}, nil
	}
	op, err := need(opener())
	if err != nil {
		return plan{}, err
	}
	return plan{argv: []string{op, path}}, nil
}

func dirPlan(path string, ssh bool) (plan, error) {
	if strings.HasPrefix(strings.ToLower(filepath.Base(path)), "kicad") {
		if ssh {
			nvim, err := need("nvim")
			if err != nil {
				return plan{}, err
			}
			return plan{argv: []string{nvim, path}}, nil
		}
		if runtime.GOOS == "darwin" {
			open, err := need("open")
			if err != nil {
				return plan{}, err
			}
			return plan{argv: []string{open, "-a", "Kicad", path}}, nil
		}
		xdg, err := need("xdg-open")
		if err != nil {
			return plan{}, err
		}
		return plan{argv: []string{xdg, path}}, nil
	}
	if ssh {
		nvim, err := need("nvim")
		if err != nil {
			return plan{}, err
		}
		return plan{argv: []string{nvim, path}}, nil
	}
	op, err := need(opener())
	if err != nil {
		return plan{}, err
	}
	return plan{argv: []string{op, path}}, nil
}

func kittenPlan(action, path string) (plan, error) {
	ctl, err := remoteCtl()
	if err != nil {
		return plan{}, err
	}
	return plan{argv: []string{ctl, "@", "kitten", kittenScript, action, path}}, nil
}

func archiveTools(kind string) []string {
	if tool, ok := singleDecompressors[kind]; ok {
		return []string{tool}
	}
	var tools []string
	for _, e := range extractors[kind] {
		tools = append(tools, e.tool)
	}
	return tools
}

// archivePlan 返回 ok=false 表示没有可用的解压命令，调用方自行兜底。
func archivePlan(src, stem, kind string) (p plan, ok bool) {
	base := filepath.Join(filepath.Dir(src), stem)
	dst, err := uniquePath(base)
	if err != nil {
		return plan{}, false
	}

	if tool, isSingle := singleDecompressors[kind]; isSingle {
		if !has(tool) {
			return plan{}, false
		}
		return plan{
			argv:       []string{tool, "-dc", src},
			stdoutPath: filepath.Join(dst, stem),
			hasStdout:  true,
			mkdirPath:  dst,
			note:       "已解压到 " + dst,
			hint:       extractHint,
		}, true
	}

	for _, e := range extractors[kind] {
		if !has(e.tool) {
			continue
		}
		argv := make([]string, len(e.tpl))
		for i, a := range e.tpl {
			a = strings.ReplaceAll(a, "{src}", src)
			a = strings.ReplaceAll(a, "{dst}", dst)
			argv[i] = a
		}
		return plan{
			argv:      argv,
			mkdirPath: dst,
			note:      "已解压到 " + dst,
			hint:      extractHint,
		}, true
	}
	return plan{}, false
}

// resolvePath 近似 os.path.realpath：解析失败（比如路径还不存在）时退回绝对路径。
func resolvePath(target string) (string, error) {
	abs, err := filepath.Abs(target)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved, nil
	}
	return abs, nil
}

// ────────────────────────────── shell 引号 ──────────────────────────────

// 对应 Python shlex.quote：只保留 ASCII 的 \w 和 @%+=:,./-
var unsafeShellRe = regexp.MustCompile(`[^\w@%+=:,./-]`)

func shellQuote(s string) string {
	if s != "" && !unsafeShellRe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

func shellJoin(argv []string) string {
	quoted := make([]string, len(argv))
	for i, a := range argv {
		quoted[i] = shellQuote(a)
	}
	return strings.Join(quoted, " ")
}

// splitCommand 对应 Python shlex.split 的常用子集（单双引号与反斜杠转义）。
func splitCommand(s string) ([]string, error) {
	var (
		args   []string
		buf    strings.Builder
		inWord bool
		quote  rune
	)
	flush := func() {
		if inWord {
			args = append(args, buf.String())
			buf.Reset()
			inWord = false
		}
	}

	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch quote {
		case '\'':
			if r == '\'' {
				quote = 0
			} else {
				buf.WriteRune(r)
			}
			continue
		case '"':
			switch r {
			case '"':
				quote = 0
			case '\\':
				if i+1 < len(runes) {
					i++
					buf.WriteRune(runes[i])
				}
			default:
				buf.WriteRune(r)
			}
			continue
		}

		switch {
		case r == '\'' || r == '"':
			quote = r
			inWord = true
		case r == '\\':
			if i+1 < len(runes) {
				i++
				buf.WriteRune(runes[i])
				inWord = true
			}
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			flush()
		default:
			buf.WriteRune(r)
			inWord = true
		}
	}
	if quote != 0 {
		return nil, errors.New("引号未闭合")
	}
	flush()
	return args, nil
}

// ────────────────────────────── 入口 ──────────────────────────────

const usageText = `usage: xopen [-h] [-n] URL|FILE|DIR

按类型分派的 open/xdg-open wrapper，SSH 会话里走 kitty remote。

positional arguments:
  URL|FILE|DIR  要打开的目标

options:
  -h, --help    显示本帮助并退出
  -n, --print   只打印将要执行的命令，不执行

分流规则（SSH 会话由 SSH_CONNECTION/SSH_CLIENT/SSH_TTY 判定）:

  URL                SSH: <slim-kitten|kitten> @ action open_url URL
                     本地: open / xdg-open
                     （带 scheme 或形如域名即算 URL，不存在的路径优先当 URL，
                       但以 / ./ ../ ~ 开头的仍当作路径处理）
  文本文件/目录       SSH: $EDITOR（默认 nvim）/ nvim
                     本地: open / xdg-open
  视频 / 音频         SSH: ... @ kitten remote.py mpv_video|mpv_audio PATH
                     本地: mpv --no-terminal / mpv
  图片（非 svg）      SSH: kitten icat PATH（slim-kitten 不支持 icat）
                     本地: open / xdg-open
  kicad* 目录         SSH: nvim   macOS: open -a Kicad   其他: xdg-open
  压缩包              解压到同名目录（已存在则改名 -1/-2...）
                     解压工具缺失: 本地兜底 open / xdg-open，SSH 里直接报错
`

func parseArgs(args []string) (dryRun bool, target string, showHelp bool, err error) {
	endFlags := false
	haveTarget := false
	for _, a := range args {
		switch {
		case !endFlags && a == "--":
			endFlags = true
		case !endFlags && (a == "-n" || a == "--print"):
			dryRun = true
		case !endFlags && (a == "-h" || a == "--help"):
			return false, "", true, nil
		case !endFlags && strings.HasPrefix(a, "-") && a != "-":
			return false, "", false, fmt.Errorf("未知参数: %s", a)
		default:
			if haveTarget {
				return false, "", false, errors.New("只能指定一个目标")
			}
			target = a
			haveTarget = true
		}
	}
	if !haveTarget {
		return false, "", false, errors.New("缺少目标（URL|FILE|DIR）")
	}
	return dryRun, target, false, nil
}

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	dryRun, target, showHelp, err := parseArgs(args)
	if err != nil {
		eprintf("xopen: %v\n", err)
		eprintf("试试 xopen --help\n")
		return 2
	}
	if showHelp {
		fmt.Print(usageText)
		return 0
	}

	p, err := buildPlan(target, inSSH())
	if err != nil {
		eprintf("xopen: %v\n", err)
		return 1
	}

	if dryRun {
		fmt.Println(p.display())
		return 0
	}

	if p.mkdirPath != "" {
		if err := os.Mkdir(p.mkdirPath, 0o777); err != nil {
			eprintf("xopen: 无法创建目录 %s: %v\n", p.mkdirPath, err)
			return 1
		}
	}

	cmd := exec.Command(p.argv[0], p.argv[1:]...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if p.hasStdout {
		f, err := os.Create(p.stdoutPath)
		if err != nil {
			eprintf("xopen: 无法写入 %s: %v\n", p.stdoutPath, err)
			cleanupDir(p)
			return 1
		}
		defer f.Close()
		cmd.Stdout = f
	}

	rc := 0
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		switch {
		case errors.As(err, &exitErr):
			rc = exitErr.ExitCode()
		case errors.Is(err, exec.ErrNotFound):
			eprintf("xopen: 命令不存在: %s\n", p.argv[0])
			rc = 1
		case errors.Is(err, os.ErrNotExist):
			var pathErr *os.PathError
			if errors.As(err, &pathErr) {
				eprintf("xopen: 命令不存在: %s\n", pathErr.Path)
			} else {
				eprintf("xopen: 命令不存在: %s\n", p.argv[0])
			}
			rc = 1
		default:
			eprintf("xopen: %v\n", err)
			rc = 1
		}
	}

	if rc == 0 && p.note != "" {
		fmt.Println(p.note)
	}
	if rc != 0 {
		eprintf("xopen: 命令失败（退出码 %d）: %s\n", rc, p.display())
		if p.hint != "" {
			eprintf("xopen: %s\n", p.hint)
		}
		cleanupDir(p)
	}
	return rc
}

func cleanupDir(p plan) {
	if p.mkdirPath == "" {
		return
	}
	// 只在空目录时删掉，不会误删已解压出来的文件
	_ = os.Remove(p.mkdirPath)
}
