package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/qizhaoTan/Reviewer-AI/internal/config"
	"github.com/qizhaoTan/Reviewer-AI/internal/engine"
	"github.com/qizhaoTan/Reviewer-AI/internal/gitdiff"
	"github.com/qizhaoTan/Reviewer-AI/internal/ignore"
	"github.com/qizhaoTan/Reviewer-AI/internal/log"
	"github.com/qizhaoTan/Reviewer-AI/internal/provider"
	"github.com/qizhaoTan/Reviewer-AI/internal/review"
	"github.com/qizhaoTan/Reviewer-AI/internal/store"
	"github.com/qizhaoTan/Reviewer-AI/internal/tool"
	"github.com/qizhaoTan/Reviewer-AI/internal/web"
)

// version 由构建时的 -ldflags "-X main.version=..." 注入；直接 go build 时
// 保持 dev，用来区分本地构建和分发出去的版本。
var version = "dev"

func main() {
	log.InitDebug()

	// 子命令分发：只有 web 一个子命令，用 os.Args[1] 直接判断就够了，
	// 不值得为此引入 cobra。默认（无子命令）走审查流程，保持 `reviewer-ai`
	// 裸跑一次审查的既有用法不变。
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "web":
			runWeb(os.Args[2:])
			return
		case "version", "-version", "--version":
			fmt.Println(version)
			return
		}
	}
	runReview(os.Args[1:])
}

// runWeb 启动只读的历史记录查看服务。
func runWeb(args []string) {
	fs := flag.NewFlagSet("web", flag.ExitOnError)
	addr := fs.String("addr", ":8090", "address for the web viewer to listen on")
	noOpen := fs.Bool("no-open", false, "do not open the viewer in a browser on startup")
	configPath := fs.String("config", "", "path to config.json (default: ~/.reviewer/config.json or $REVIEWER_AI_CONFIG)")
	if err := fs.Parse(args); err != nil {
		fail("parse web flags: %v", err)
	}

	db, err := store.New("")
	if err != nil {
		fail("open run store: %v", err)
	}
	defer db.Close()

	// 交互功能（reply / 增量重审）要调模型，所以需要完整的配置。配置不可用时
	// 只是把 reviewer 留成 nil——页面照常能看历史记录，只是没有回复框和重审
	// 按钮。为了配置文件里少个 API key 就让整个查看服务起不来，是不划算的。
	var reviewer web.Reviewer
	if inter, err := buildInteractive(*configPath); err != nil {
		fmt.Fprintf(os.Stderr, "reviewer-ai: 交互功能不可用（%v），仅提供只读浏览\n", err)
	} else {
		inter.Deps.Store = db
		reviewer = inter
	}

	url := "http://localhost" + *addr
	fmt.Fprintf(os.Stderr, "reviewer-ai: web viewer listening on %s\n", url)

	if !*noOpen {
		// 先监听再开浏览器：ListenAndServe 是阻塞的，所以浏览器只能在另一个
		// goroutine 里开。稍等一下让端口先就绪，否则浏览器可能抢在监听之前
		// 打开、拿到一个连接被拒的错误页。
		go func() {
			time.Sleep(300 * time.Millisecond)
			if err := openBrowser(url); err != nil {
				// 打不开浏览器不该让服务起不来——URL 已经打在 stderr 上，
				// 手动点开就是了。
				fmt.Fprintf(os.Stderr, "reviewer-ai: could not open browser (%v); open %s manually\n", err, url)
			}
		}()
	}

	if err := web.NewServer(db, reviewer, *addr).ListenAndServe(); err != nil {
		fail("web server: %v", err)
	}
}

// openBrowser 用系统默认浏览器打开 url。
//
// 只认平台自带的命令，不引入第三方库：macOS 的 open、Linux 的 xdg-open、
// Windows 的 rundll32 都是系统自带的，这点小事不值得加一个依赖。
func openBrowser(url string) error {
	var name string
	var args []string
	switch runtime.GOOS {
	case "darwin":
		name = "open"
	case "windows":
		name, args = "rundll32", []string{"url.dll,FileProtocolHandler"}
	default:
		name = "xdg-open"
	}
	return exec.Command(name, append(args, url)...).Start()
}

// runReview 执行一次暂存区审查，是不带子命令时的默认行为。
func runReview(args []string) {
	fs := flag.NewFlagSet("review", flag.ExitOnError)
	configPath := fs.String("config", "", "path to config.json (default: ~/.reviewer/config.json or $REVIEWER_AI_CONFIG)")
	repoDir := fs.String("repo", ".", "path to the git repository to review")
	fresh := fs.Bool("fresh", false, "ignore any resumable run for these changes and start a new review from scratch")
	baseRev := fs.String("base", "", "review this branch's own changes against a base revision (e.g. -base=dev), "+
		"equivalent to what `git merge --squash` would stage; default is to review the staged changes")
	if err := fs.Parse(args); err != nil {
		fail("parse flags: %v", err)
	}

	repoAbs, err := filepath.Abs(*repoDir)
	if err != nil {
		fail("resolve repo path: %v", err)
	}

	ctx := context.Background()

	// 配置要在采集变更之前加载：auto_stage 决定了要不要先 `git add -A`，
	// 而那必须发生在 LoadStaged 读取索引之前。
	path := *configPath
	if path == "" {
		path, err = config.DefaultPath()
		if err != nil {
			fail("resolve default config path: %v", err)
		}
	}
	cfgFile, err := config.LoadMerged(path, ".")
	if err != nil {
		fail("load config: %v", err)
	}
	modelCfg, err := cfgFile.Resolve()
	if err != nil {
		fail("resolve model config: %v", err)
	}

	var changes []gitdiff.Change
	if *baseRev != "" {
		// -base 模式刻意不 auto-stage：这条路径要求工作区干净（见 checkBaseReviewable），
		// 而 diff 是按 HEAD 算的，stage 一把只会制造一个 diff 根本不看的脏索引。
		if err := checkBaseReviewable(ctx, repoAbs, *baseRev); err != nil {
			fail("%v", err)
		}
		changes, err = gitdiff.LoadDiffRange(ctx, repoAbs, *baseRev, cfgFile.Ignore...)
		if err != nil {
			fail("load changes against %s: %v", *baseRev, err)
		}
		if len(changes) == 0 {
			fmt.Printf("No changes to review against %s.\n", *baseRev)
			return
		}
	} else {
		if cfgFile.AutoStage {
			if err := gitdiff.StageAll(ctx, repoAbs); err != nil {
				fail("auto-stage changes: %v", err)
			}
		}
		changes, err = gitdiff.LoadStaged(ctx, repoAbs, cfgFile.Ignore...)
		if err != nil {
			fail("load staged changes: %v", err)
		}
		if len(changes) == 0 {
			fmt.Println("No staged changes to review.")
			return
		}
	}

	branch, err := gitdiff.CurrentBranch(ctx, repoAbs)
	if err != nil {
		fail("resolve current branch: %v", err)
	}

	db, err := store.New("")
	if err != nil {
		fail("open run store: %v", err)
	}
	defer db.Close()

	deps, _, err := buildDeps(cfgFile, modelCfg, changes, anchorFileReader(ctx, repoAbs, cfgFile.Ignore...))
	if err != nil {
		fail("%v", err)
	}
	deps.Store = db
	deps.Fresh = *fresh

	run, err := engine.Run(ctx, deps, repoAbs, branch, *baseRev, changes, modelCfg.Timeout())
	if err != nil {
		fail("%v", err)
	}

	fmt.Print(review.Render(run.Report()))
}

// anchorFileReader 构造 anchor 定位的二级数据源：diff 里定位不到时，读文件全文
// 再找一次。必要性在于 hunk 只带前后 3 行上下文，而模型常常从 read_file 的完整
// 输出里抄 anchor，抄到 3 行之外的代码在 diff 里根本不存在。
//
// 判据只有一条，两种审查模式共用：工作区里的这个文件，还是 diff 描述的那一份吗？
// 工作区一旦领先于索引（改了但没 git add），读到的就是另一个版本，算出来的行号会
// 指向错误的位置。这类文件一律不读，宁可没有行号——行号错得离谱比没有行号更有害，
// 因为它看起来是对的。
//
// 不必为 -base 模式单开分支：那条路径的 checkBaseReviewable 已经强制工作区干净，
// WorkTreeModifiedPaths 自然返回空，同一段逻辑得出同样的结论。
//
// 拿不到状态时返回 nil（整体关闭二级定位）而不是让审查失败：定位是锦上添花，
// 不该因为它把整次审查搞挂。
func anchorFileReader(ctx context.Context, repoAbs string, rules ...string) review.FileReader {
	modified, err := gitdiff.WorkTreeModifiedPaths(ctx, repoAbs)
	if err != nil {
		return nil
	}
	skip := make(map[string]struct{}, len(modified))
	for _, p := range modified {
		skip[p] = struct{}{}
	}

	return func(path string) ([]byte, bool) {
		if ignore.Excluded(rules, repoAbs, path) {
			return nil, false
		}
		if _, dirty := skip[path]; dirty {
			return nil, false
		}
		// 路径由模型提供。submit_review 已经校验过它属于本次改动，这里再挡一道
		// 是纵深防御：这个闭包直接读磁盘，不该把安全性寄托在上游校验没被绕过。
		if path == "" || filepath.IsAbs(path) || strings.ContainsRune(path, 0) {
			return nil, false
		}
		full := filepath.Join(repoAbs, filepath.Clean(path))
		if !strings.HasPrefix(full, repoAbs+string(filepath.Separator)) {
			return nil, false
		}
		data, err := os.ReadFile(full)
		if err != nil {
			return nil, false
		}
		return data, true
	}
}

// checkBaseReviewable 在按 base 审查之前做两项前置校验。
//
// 一是工作区必须干净：base...HEAD 是按 HEAD 这个提交算出来的，而模型用
// read_file 读到的是工作区里的文件。工作区有未提交的改动，这两者就对不上，
// 模型会拿着一份跟 diff 不一致的代码下判断。
//
// 二是必须能干净地合进 base：合不上就说明这份 diff 还不是最终要进 base 的内容，
// 冲突解完代码会变，现在审等于审一个不存在的版本。
//
// 冲突检测依赖 git 2.38+ 的只读 merge-tree；版本不够时降级为跳过并提示，
// 不让 git 版本旧变成整个功能不可用。
func checkBaseReviewable(ctx context.Context, repoAbs, baseRev string) error {
	if _, err := gitdiff.ResolveRevision(ctx, repoAbs, baseRev); err != nil {
		return err
	}

	dirty, err := gitdiff.WorkTreeDirtyPaths(ctx, repoAbs)
	if err != nil {
		return err
	}
	if len(dirty) > 0 {
		return fmt.Errorf("work tree is not clean (%s); reviewing against %s compares committed history, "+
			"so commit or stash these changes first", summarizePaths(dirty), baseRev)
	}

	conflicts, err := gitdiff.MergeConflicts(ctx, repoAbs, baseRev)
	if errors.Is(err, gitdiff.ErrMergeTreeUnsupported) {
		fmt.Fprintf(os.Stderr, "reviewer-ai: 跳过合并冲突预检（需要 git 2.38+）\n")
		return nil
	}
	if err != nil {
		return err
	}
	if len(conflicts) > 0 {
		return fmt.Errorf("merging into %s would conflict in %s; resolve the conflicts first, "+
			"since the code that lands in %s will differ from what is reviewed here",
			baseRev, summarizePaths(conflicts), baseRev)
	}
	return nil
}

// summarizePaths 把路径列表压成一行，超过 maxListedPaths 条时只列前几条加计数——
// 一个分支冲突上百个文件时，把它们全打出来会把真正的错误信息冲走。
func summarizePaths(paths []string) string {
	const maxListedPaths = 5
	if len(paths) <= maxListedPaths {
		return strings.Join(paths, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(paths[:maxListedPaths], ", "), len(paths)-maxListedPaths)
}

func fail(format string, args ...any) {
	log.Error(fmt.Sprintf(format, args...))
	os.Exit(1)
}

// readOnlyTools returns the tools shared by all stages and the MySQL source identity for run reuse.
func readOnlyTools(cfg *config.File) ([]tool.ITool, string, error) {
	tools := []tool.ITool{
		tool.ReadFileTool{Ignore: cfg.Ignore},
		tool.GlobTool{Ignore: cfg.Ignore},
		tool.GrepTool{Ignore: slices.Concat(cfg.Ignore, cfg.GrepIgnore)},
	}
	sources := make(map[string]tool.MySQLSource)
	for name, source := range cfg.MySQL {
		if source == nil {
			continue
		}
		dsn := os.Getenv(source.DSNEnv)
		if dsn == "" {
			return nil, "", fmt.Errorf("MySQL source %q: set environment variable %q to the read-only account's DSN", name, source.DSNEnv)
		}
		sources[name] = tool.MySQLSource{Description: source.Description, DSN: dsn}
	}
	if len(sources) == 0 {
		return tools, "", nil
	}
	mysql, err := tool.NewMySQLTool(sources)
	if err != nil {
		return nil, "", err
	}
	return append(tools, mysql), mysql.PolicyKey(), nil
}

// buildDeps 组装跑一次审查所需的依赖。Store 由调用方填——两条入口
// （命令行审查、Web 交互）各自管理数据库的生命周期。
//
// 收尾工具三个阶段各不相同：初审用 submit_review 提交意见，复核用
// submit_verdict 给单条意见下裁决，reply 用 withdraw_finding 撤回。
func buildDeps(cfgFile *config.File, modelCfg config.ModelConfig, changes []gitdiff.Change, readFile review.FileReader) (engine.Deps, []tool.ITool, error) {
	llm, err := provider.New(modelCfg.ToProviderConfig())
	if err != nil {
		return engine.Deps{}, nil, fmt.Errorf("create provider: %w", err)
	}
	readTools, mysqlPolicy, err := readOnlyTools(cfgFile)
	if err != nil {
		return engine.Deps{}, nil, err
	}
	return engine.Deps{
		Ignore:              cfgFile.Ignore,
		GrepIgnore:          cfgFile.GrepIgnore,
		MySQLPolicy:         mysqlPolicy,
		LLM:                 llm,
		Tools:               append(slices.Clone(readTools), tool.SubmitReviewTool{Changes: changes, ReadFile: readFile}),
		CritiqueTools:       append(slices.Clone(readTools), tool.CritiqueVerdictTool{}),
		CritiqueConcurrency: cfgFile.Critique.ConcurrencyOrDefault(),
		CritiqueMaxTurns:    cfgFile.Critique.MaxTurnsOrDefault(),
		LanguagePrompt:      cfgFile.LanguagePromptOrDefault(),
	}, readTools, nil
}

// buildInteractive 为 Web 侧装配交互能力。返回的 Interactive 还缺 Deps.Store，
// 由调用方填上自己打开的那个数据库。
//
// Deps.Tools 这里留着 submit_review 但 Changes 为空：增量重审时 engine.Run
// 会用到它，而那时真正的 changes 由 Rereview 现场采集——工具实例上的 Changes
// 只用于 anchor 反推行号，留空时意见降级成文件级，不会出错。
func buildInteractive(configPath string) (*engine.Interactive, error) {
	path := configPath
	if path == "" {
		var err error
		path, err = config.DefaultPath()
		if err != nil {
			return nil, fmt.Errorf("resolve default config path: %w", err)
		}
	}
	cfgFile, err := config.LoadMerged(path, ".")
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	modelCfg, err := cfgFile.Resolve()
	if err != nil {
		return nil, fmt.Errorf("resolve model config: %w", err)
	}
	// readFile 传 nil：Web 服务同时面向多个仓库，装配这一刻还不知道待会儿要重审
	// 哪一个，拿不到 repoAbs 就构造不出 reader。代价是 Web 侧增量重审只能在 diff
	// 内定位 anchor，落到 hunk 外的 anchor 会退化成文件级意见。要补的话得让
	// engine 在 Run 时按 repoRoot 现场构造 reader，而不是在这里预先装配。
	deps, readTools, err := buildDeps(cfgFile, modelCfg, nil, nil)
	if err != nil {
		return nil, err
	}
	return &engine.Interactive{
		Deps:       deps,
		ReplyTools: append(readTools, tool.WithdrawFindingTool{}),
		Timeout:    modelCfg.Timeout(),
		AutoStage:  cfgFile.AutoStage,
	}, nil
}
