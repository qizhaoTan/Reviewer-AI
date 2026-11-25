package engine

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/qizhaoTan/Reviewer-AI/internal/gitdiff"
	"github.com/qizhaoTan/Reviewer-AI/internal/log"
	"github.com/qizhaoTan/Reviewer-AI/internal/review"
	"github.com/qizhaoTan/Reviewer-AI/internal/store"
	"github.com/qizhaoTan/Reviewer-AI/internal/tool"
)

// Interactive 实现 Web 侧需要的两个交互动作（reply / 增量重审）。
//
// 它是 web.Reviewer 接口的实现，但刻意不 import web：依赖方向是 cmd 把
// *Interactive 注入 web，engine 不知道 web 的存在。
type Interactive struct {
	// Deps 是跑一次完整审查所需的依赖，与命令行路径共用同一份。
	Deps Deps

	// ReplyTools 是 reply 对话可用的工具：只读工具 + withdraw_finding。
	// 与 Deps.Tools 分开的理由同 Deps.CritiqueTools——每个阶段的收尾工具不同，
	// reply 里不该出现 submit_review（它无权重写整份审查结论）。
	ReplyTools []tool.ITool

	// ReplyMaxTurns 是单次 reply 对话的轮数上限，<=0 时取 engine 的默认值。
	ReplyMaxTurns int

	// Timeout 是单次动作的总预算，透传给底层的 tool loop。
	Timeout time.Duration

	// LoadStaged 采集指定仓库当前的暂存区快照，增量重审要拿它跟基线比。
	// 做成字段而不是直接调 gitdiff.LoadStaged，是为了测试能注入一份固定的
	// 快照，不必真的建一个 git 仓库。
	LoadStaged func(ctx context.Context, repoDir string) ([]gitdiff.Change, error)

	// LoadDiffRange 采集 base...HEAD 的变更，`-base` 模式下的增量重审用它替代
	// LoadStaged。与 LoadStaged 同理做成字段，方便测试注入。
	LoadDiffRange func(ctx context.Context, repoDir, base string) ([]gitdiff.Change, error)

	// AutoStage 为 true 时，增量重审在采集快照之前先把工作区的改动全部
	// stage 一次（对应配置里的 auto_stage）。重审按钮的语义就是"我已按意见
	// 改完"，让用户先手动 add 一次是多余的一步。
	AutoStage bool

	// StageAll 执行自动 stage，仅在 AutoStage 为 true 时调用。
	// 与 LoadStaged 同理做成字段，方便测试注入。
	StageAll func(ctx context.Context, repoDir string) error
}

// Reply 就用户对 findingID 这条意见的异议跑一次对话，把结论与讨论记录落盘。
//
// 落盘只写 findings 一列（store.SaveFindings），不做整行 upsert：命令行可能
// 正在同一条记录上跑审查，整行写回会用这份读旧了的快照盖掉它的进展。
func (i *Interactive) Reply(ctx context.Context, runID, findingID, userReply string) (*store.Run, error) {
	run, err := i.Deps.Store.LoadRun(ctx, runID)
	if err != nil {
		return nil, fmt.Errorf("load run %s: %w", runID, err)
	}
	if run == nil {
		return nil, fmt.Errorf("run %s does not exist", runID)
	}

	if !i.Deps.matchesToolPolicy(run.Messages) {
		return nil, fmt.Errorf("file exclusions or MySQL sources have changed; start a new review before discussing this finding")
	}
	idx := indexOfFinding(run.Findings, findingID)
	if idx < 0 {
		return nil, fmt.Errorf("run %s has no finding %s", runID, findingID)
	}
	f := run.Findings[idx]

	repoAbs, _, _ := splitRunKey(run.RepoPath)
	ctx, cancel := i.withTimeout(ctx)
	defer cancel()

	outcome, err := Reply(ctx, ReplyDeps{
		LLM:            i.Deps.LLM,
		Tools:          i.ReplyTools,
		RepoRoot:       repoAbs,
		MaxTurns:       i.ReplyMaxTurns,
		LanguagePrompt: i.Deps.LanguagePrompt,
	}, f, PatchForFile(run.Snapshot, f.File), userReply, f.Discussion)
	if err != nil {
		return nil, fmt.Errorf("reply about finding %s: %w", findingID, err)
	}

	// 讨论记录一律追加，无论模型是撤回还是坚持——用户下次翻这条意见时
	// 该看到完整的往复，而不只是最后的结论。
	run.Findings[idx].Discussion = append(run.Findings[idx].Discussion, outcome.Messages...)
	if outcome.Withdrawn {
		run.Findings[idx].Status = review.StatusWithdrawn
	}

	if err := i.Deps.Store.SaveFindings(ctx, runID, run.Findings); err != nil {
		return nil, fmt.Errorf("persist reply outcome: %w", err)
	}
	log.Info("reply 完成", "runID", runID, "findingID", findingID, "withdrawn", outcome.Withdrawn)
	return run, nil
}

// Rereview 基于 runID 这次审查做一次增量重审：只把真正改动过的文件重新送审，
// 未改动文件的意见原样带进新记录。
//
// 结果写成一条**新的** Run（ParentRunID 指回基线），而不是原地更新旧记录：
// 旧记录是那次审查的事实存档，用户按意见改完代码之后，"上次报了什么、这次
// 还剩什么"是两条独立的信息，覆盖掉前者就没法对比了。
func (i *Interactive) Rereview(ctx context.Context, runID string) (*store.Run, error) {
	base, err := i.Deps.Store.LoadRun(ctx, runID)
	if err != nil {
		return nil, fmt.Errorf("load run %s: %w", runID, err)
	}
	if base == nil {
		return nil, fmt.Errorf("run %s does not exist", runID)
	}
	// Carried findings include their discussions and earlier tool results.
	if !i.Deps.matchesToolPolicy(base.Messages) {
		return nil, fmt.Errorf("file exclusions or MySQL sources have changed; start a new review before re-reviewing this run")
	}

	repoAbs, branch, baseRev := splitRunKey(base.RepoPath)
	if baseRev == "" {
		baseRev = base.BaseRev // 兼容 runKey 里没有 base 段的旧记录
	}

	current, err := i.reloadSnapshot(ctx, repoAbs, baseRev)
	if err != nil {
		return nil, err
	}

	split := review.DiffSnapshot(base.Snapshot, current)
	carried := review.CarryOverFindings(base.Findings, split.Unchanged)
	log.Info("增量重审",
		"runID", runID, "unchanged", len(split.Unchanged), "changed", len(split.Changed),
		"vanished", len(split.Vanished), "carried", len(carried))

	if len(split.Changed) == 0 {
		return nil, fmt.Errorf("no file has changed since run %s; there is nothing to re-review", runID)
	}

	// 只把改动过的文件送审。engine.Run 内部按快照内容 hash 找历史记录，
	// 这个子集的 hash 与任何完整快照都不同，所以不会误命中基线那次的缓存。
	fresh, err := Run(ctx, i.Deps, repoAbs, branch, baseRev, split.Changed, i.timeout())
	if err != nil {
		return nil, fmt.Errorf("re-review changed files: %w", err)
	}

	// 合并成一条新记录：快照是当前的完整暂存区（下次重审要拿它当基线，
	// 只存改动子集会让未变化的文件下次被误判成"新增"），意见是带过来的
	// 加上新审出来的。
	merged := store.Run{
		ID:          store.NewRunID(),
		RepoPath:    base.RepoPath,
		Status:      store.StatusCompleted,
		Snapshot:    current,
		Messages:    fresh.Messages,
		Findings:    renumber(append(carried, fresh.Findings...)),
		Summary:     fresh.Summary,
		Critiqued:   fresh.Critiqued,
		ParentRunID: base.ID,
		BaseRev:     baseRev,
	}
	if err := i.Deps.Store.SaveRun(ctx, merged); err != nil {
		return nil, fmt.Errorf("save re-review run: %w", err)
	}
	return &merged, nil
}

// renumber 重新分配 f1/f2/... 的 ID。
//
// 必须做：带过来的意见和新审出来的各自从 f1 开始编号，直接拼起来必然出现
// 重复 ID，而 reply 正是靠 ID 定位意见的——重复就意味着用户的回复会打在
// 另一条意见上。
func renumber(findings []review.Finding) []review.Finding {
	out := make([]review.Finding, len(findings))
	for i, f := range findings {
		f.ID = fmt.Sprintf("f%d", i+1)
		out[i] = f
	}
	return out
}

// indexOfFinding 返回 id 对应意见的下标，找不到时返回 -1。
func indexOfFinding(findings []review.Finding, id string) int {
	for i, f := range findings {
		if f.ID == id {
			return i
		}
	}
	return -1
}

// splitRunKey 把 runKey 拆回仓库路径、分支与基准 revision，是 buildRunKey 的
// 逆操作。
//
// 先剥 base 段再剥分支段：base 段带 "#base=" 这个固定前缀，能可靠地识别出来，
// 剥掉之后剩下的就是老形状的 "repo#branch"。分支段仍用 LastIndex 找分隔符，
// 因为仓库路径本身可能含 '#'。
//
// 两段都找不到时整串当仓库路径——阶段一之前的旧记录存的是裸路径。
func splitRunKey(key string) (repoAbs, branch, baseRev string) {
	if idx := strings.LastIndex(key, baseKeySuffix); idx >= 0 {
		baseRev = key[idx+len(baseKeySuffix):]
		key = key[:idx]
	}
	idx := strings.LastIndex(key, "#")
	if idx < 0 {
		return key, "", baseRev
	}
	return key[:idx], key[idx+1:], baseRev
}

func (i *Interactive) timeout() time.Duration {
	if i.Timeout <= 0 {
		return defaultInteractiveTimeout
	}
	return i.Timeout
}

func (i *Interactive) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, i.timeout())
}

// reloadSnapshot 按基线那次的审查模式重新采集一份当前快照，供增量重审比较。
//
// 两种模式的"当前状态"含义不同，不能混用：暂存区审查看的是索引，所以先按
// AutoStage 补一次 git add；base 审查看的是 base...HEAD，改动得先提交才算数，
// 这时候去 stage 工作区反而会制造出一个脏索引，而 diff 根本不看它。
func (i *Interactive) reloadSnapshot(ctx context.Context, repoAbs, baseRev string) ([]gitdiff.Change, error) {
	if baseRev != "" {
		current, err := i.loadDiffRange(ctx, repoAbs, baseRev)
		if err != nil {
			return nil, fmt.Errorf("load changes against %s for %s: %w", baseRev, repoAbs, err)
		}
		if len(current) == 0 {
			return nil, fmt.Errorf("%s has no changes against %s; commit your fixes before re-reviewing", repoAbs, baseRev)
		}
		return current, nil
	}

	if i.AutoStage {
		if err := i.stageAll(ctx, repoAbs); err != nil {
			return nil, fmt.Errorf("auto-stage changes in %s: %w", repoAbs, err)
		}
	}
	current, err := i.loadStaged(ctx, repoAbs)
	if err != nil {
		return nil, fmt.Errorf("load staged changes for %s: %w", repoAbs, err)
	}
	if len(current) == 0 {
		return nil, fmt.Errorf("nothing is staged in %s; stage your fixes before re-reviewing", repoAbs)
	}
	return current, nil
}

func (i *Interactive) loadDiffRange(ctx context.Context, repoDir, baseRev string) ([]gitdiff.Change, error) {
	if i.LoadDiffRange != nil {
		return i.LoadDiffRange(ctx, repoDir, baseRev)
	}
	return gitdiff.LoadDiffRange(ctx, repoDir, baseRev, i.Deps.Ignore...)
}

func (i *Interactive) loadStaged(ctx context.Context, repoDir string) ([]gitdiff.Change, error) {
	if i.LoadStaged != nil {
		return i.LoadStaged(ctx, repoDir)
	}
	return gitdiff.LoadStaged(ctx, repoDir, i.Deps.Ignore...)
}

func (i *Interactive) stageAll(ctx context.Context, repoDir string) error {
	if i.StageAll != nil {
		return i.StageAll(ctx, repoDir)
	}
	return gitdiff.StageAll(ctx, repoDir)
}

// defaultInteractiveTimeout 只在调用方没有填 Timeout 时兜底。
const defaultInteractiveTimeout = 10 * time.Minute
