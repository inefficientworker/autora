package bot

import (
	"context"
	"fmt"
	"html"
	"strconv"
	"strings"
	"time"

	"github.com/inefficientworker/autora/oci"
	"github.com/inefficientworker/autora/store"

	tgbot "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

const listPageSize = 6

func (b *Bot) handleMessage(ctx context.Context, _ *tgbot.Bot, update *models.Update) {
	if update == nil || update.Message == nil || update.Message.From == nil {
		return
	}
	msg := update.Message
	text := strings.TrimSpace(msg.Text)
	if strings.HasPrefix(text, "/") {
		cmd := parseCommand(text)
		b.handleCommand(ctx, msg, cmd)
		return
	}

	sess, ok := b.getSession(msg.From.ID)
	if ok {
		b.handleWizardText(ctx, msg, sess)
		return
	}
	b.sendHTML(ctx, msg.Chat.ID, "请点击 /new 创建开机任务，或点击 /list 查看现有任务。")
}

func parseCommand(text string) string {
	fields := strings.Fields(strings.TrimSpace(text))
	if len(fields) == 0 {
		return ""
	}
	cmd := fields[0]
	if idx := strings.IndexByte(cmd, '@'); idx >= 0 {
		cmd = cmd[:idx]
	}
	return strings.ToLower(cmd)
}

func (b *Bot) handleCommand(ctx context.Context, msg *models.Message, cmd string) {
	chatID := msg.Chat.ID
	userID := msg.From.ID

	switch {
	case cmd == "/start" || cmd == "/help":
		b.sendMainMenu(ctx, chatID)
		return
	case cmd == "/new":
		b.startNewWizard(ctx, userID, chatID)
		return
	case cmd == "/list":
		b.renderTaskList(ctx, chatID, 1)
		return
	case strings.HasPrefix(cmd, "/list_"):
		page, err := strconv.Atoi(strings.TrimPrefix(cmd, "/list_"))
		if err != nil || page < 1 {
			b.sendHTML(ctx, chatID, "❌ 无效的页码，请点击 /list 查看任务列表。")
			return
		}
		b.renderTaskList(ctx, chatID, page)
		return
	case cmd == "/profiles":
		b.renderProfiles(ctx, chatID)
		return
	case strings.HasPrefix(cmd, "/prof_test_"):
		idx, err := strconv.Atoi(strings.TrimPrefix(cmd, "/prof_test_"))
		profiles := b.oci.Profiles()
		if err != nil || idx < 1 || idx > len(profiles) {
			b.sendHTML(ctx, chatID, "❌ Profile 编号无效，请点击 /profiles 查看列表。")
			return
		}
		b.handleTestProfile(ctx, chatID, idx, profiles[idx-1])
		return
	case cmd == "/cancel":
		if b.deleteSession(userID) {
			b.sendHTML(ctx, chatID, "已取消当前创建向导。\n\n🏠 返回主菜单：/start")
			return
		}
		b.sendHTML(ctx, chatID, "当前没有进行中的向导操作。\n\n🏠 返回主菜单：/start")
		return
	case strings.HasPrefix(cmd, "/task_"):
		taskID, ok := parsePositiveID(cmd, "/task_")
		if !ok {
			b.sendHTML(ctx, chatID, "❌ 无效的任务 ID，请点击 /list 查看任务。")
			return
		}
		b.renderTaskDetail(ctx, chatID, taskID, "")
		return
	case strings.HasPrefix(cmd, "/pause_"):
		taskID, ok := parsePositiveID(cmd, "/pause_")
		if !ok {
			b.sendHTML(ctx, chatID, "❌ 无效的任务 ID。")
			return
		}
		if err := b.scheduler.PauseTask(ctx, taskID); err != nil {
			b.sendHTML(ctx, chatID, "❌ 暂停失败："+html.EscapeString(err.Error()))
			return
		}
		b.renderTaskDetail(ctx, chatID, taskID, "⏸ 任务已暂停")
		return
	case strings.HasPrefix(cmd, "/resume_"):
		taskID, ok := parsePositiveID(cmd, "/resume_")
		if !ok {
			b.sendHTML(ctx, chatID, "❌ 无效的任务 ID。")
			return
		}
		if err := b.scheduler.ResumeTask(ctx, taskID); err != nil {
			b.sendHTML(ctx, chatID, "❌ 恢复失败："+html.EscapeString(err.Error()))
			return
		}
		b.renderTaskDetail(ctx, chatID, taskID, "▶️ 任务已恢复运行")
		return
	case strings.HasPrefix(cmd, "/run_"):
		taskID, ok := parsePositiveID(cmd, "/run_")
		if !ok {
			b.sendHTML(ctx, chatID, "❌ 无效的任务 ID。")
			return
		}
		if err := b.scheduler.TriggerNow(ctx, taskID); err != nil {
			b.sendHTML(ctx, chatID, "❌ 触发失败："+html.EscapeString(err.Error()))
			return
		}
		b.renderTaskDetail(ctx, chatID, taskID, "⚡ 已触发一次立即执行")
		return
	case strings.HasPrefix(cmd, "/clone_"):
		taskID, ok := parsePositiveID(cmd, "/clone_")
		if !ok {
			b.sendHTML(ctx, chatID, "❌ 无效的任务 ID。")
			return
		}
		task, err := b.store.GetTask(ctx, taskID)
		if err != nil {
			b.sendHTML(ctx, chatID, "❌ 加载任务失败：任务不存在或已被删除。\n\n📋 返回列表：/list")
			return
		}
		b.startCloneWizard(ctx, userID, chatID, task)
		return
	case strings.HasPrefix(cmd, "/del_confirm_"):
		taskID, ok := parsePositiveID(cmd, "/del_confirm_")
		if !ok {
			b.sendHTML(ctx, chatID, "❌ 无效的任务 ID。")
			return
		}
		if err := b.scheduler.DeleteTask(ctx, taskID); err != nil {
			b.sendHTML(ctx, chatID, "❌ 删除失败："+html.EscapeString(err.Error()))
			return
		}
		b.sendHTML(ctx, chatID, fmt.Sprintf("🗑 任务 <b>#%d</b> 已删除。", taskID))
		b.renderTaskList(ctx, chatID, 1)
		return
	case strings.HasPrefix(cmd, "/del_"):
		taskID, ok := parsePositiveID(cmd, "/del_")
		if !ok {
			b.sendHTML(ctx, chatID, "❌ 无效的任务 ID。")
			return
		}
		t, err := b.store.GetTask(ctx, taskID)
		if err != nil {
			b.sendHTML(ctx, chatID, "❌ 任务不存在或已被删除。\n\n📋 返回列表：/list")
			return
		}
		b.sendHTML(ctx, chatID, fmt.Sprintf(
			"⚠️ 确认永久删除任务 <b>#%d %s</b> 吗？\n\n🗑 确认删除：/del_confirm_%d\n⬅️ 取消并返回详情：/task_%d",
			t.ID, html.EscapeString(t.Name), t.ID, t.ID,
		))
		return
	}

	if b.handleWizardCommand(ctx, msg, cmd) {
		return
	}
	b.sendHTML(ctx, chatID, "未知命令，请点击 /start 查看可用功能。")
}

func parsePositiveID(cmd, prefix string) (int64, bool) {
	raw := strings.TrimPrefix(cmd, prefix)
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

func (b *Bot) handleTestProfile(ctx context.Context, chatID int64, idx int, profName string) {
	loadingID := b.sendHTML(ctx, chatID, fmt.Sprintf("⏳ 正在测试 <code>%s</code> ...", html.EscapeString(profName)))

	testCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	res, err := b.oci.TestProfile(testCtx, profName)

	var text string
	if err != nil {
		text = fmt.Sprintf("❌ <b>Profile 测试失败：</b><code>%s</code>\n\n原因：%s\n\n🔄 重新测试：/prof_test_%d\n⬅️ 返回账号列表：/profiles",
			html.EscapeString(profName),
			html.EscapeString(err.Error()),
			idx,
		)
	} else {
		text = fmt.Sprintf("✅ <b>Profile 连通正常：</b><code>%s</code>\n\n• Region：<code>%s</code>\n• Compartment：<code>%s</code>\n• 可用区 (%d)：\n  - <code>%s</code>\n\n🔄 重新测试：/prof_test_%d\n⬅️ 返回账号列表：/profiles",
			html.EscapeString(res.Profile),
			html.EscapeString(res.Region),
			html.EscapeString(shortenOCID(res.CompartmentOCID)),
			res.ADCount,
			html.EscapeString(strings.Join(res.ADNames, "\n  - ")),
			idx,
		)
	}
	b.editOrSendHTML(ctx, chatID, loadingID, text)
}

func (b *Bot) sendMainMenu(ctx context.Context, chatID int64) {
	text := "🤖 <b>Autora — OCI 定时开机助手</b>\n\n" +
		"• 并发调度多个 Oracle Cloud 开机任务\n" +
		"• 失败仅记录日志并静默等待下次触发\n" +
		"• 开机成功立即推送通知与公网 IP\n\n" +
		"<b>请点击操作：</b>\n" +
		"➕ /new — 创建新的定时开机任务\n" +
		"📋 /list — 查看与管理所有任务\n" +
		"☁️ /profiles — 查看与测试 OCI 账号\n" +
		"❌ /cancel — 取消当前向导输入"

	b.sendHTML(ctx, chatID, text)
}

func (b *Bot) renderProfiles(ctx context.Context, chatID int64) {
	names := b.oci.Profiles()
	if len(names) == 0 {
		b.sendHTML(ctx, chatID, "未配置任何 OCI Profile。\n\n🏠 返回主菜单：/start")
		return
	}

	var sb strings.Builder
	sb.WriteString("☁️ <b>已配置的 OCI Profiles</b>\n\n")

	for i, name := range names {
		defs, err := b.oci.ProfileDefaults(name)
		if err != nil {
			continue
		}
		subStatus := "未设置"
		if defs.DefaultSubnetOCID != "" {
			subStatus = shortenOCID(defs.DefaultSubnetOCID)
		}
		sshStatus := "未设置"
		if defs.DefaultSSHAuthorizedKeys != "" {
			sshStatus = "已配置"
		}
		fmt.Fprintf(&sb, "%d. <b>%s</b> (<code>%s</code>)\n   默认子网: <code>%s</code> | SSH: %s\n   🔌 测试连通性：/prof_test_%d\n\n",
			i+1,
			html.EscapeString(name),
			html.EscapeString(defs.Region),
			html.EscapeString(subStatus),
			sshStatus,
			i+1,
		)
	}
	sb.WriteString("➕ 新建任务：/new\n🏠 返回主菜单：/start")

	b.sendHTML(ctx, chatID, sb.String())
}

func (b *Bot) renderTaskList(ctx context.Context, chatID int64, page int) {
	tasks, err := b.store.ListTasks(ctx)
	if err != nil {
		b.sendHTML(ctx, chatID, "❌ 加载任务列表失败："+html.EscapeString(err.Error()))
		return
	}

	if len(tasks) == 0 {
		b.sendHTML(ctx, chatID, "📋 当前没有任何开机任务。\n\n➕ 创建第一个任务：/new\n🏠 返回主菜单：/start")
		return
	}

	totalPages := (len(tasks) + listPageSize - 1) / listPageSize
	if page < 1 {
		page = 1
	}
	if page > totalPages {
		page = totalPages
	}

	start := (page - 1) * listPageSize
	end := min(start+listPageSize, len(tasks))

	var sb strings.Builder
	fmt.Fprintf(&sb, "📋 <b>任务列表</b>（共 %d 个，第 %d/%d 页）\n\n", len(tasks), page, totalPages)

	for _, t := range tasks[start:end] {
		nextStr := "-"
		if t.NextRunAt != nil && t.Status == store.StatusActive {
			nextStr = formatRelativeOrClock(*t.NextRunAt, b.loc)
		}
		fmt.Fprintf(&sb, "%s <b>#%d %s</b> [%s]\n   <code>%s</code> | 尝试 %d 次 | 下次: %s\n   🔎 详情：/task_%d\n\n",
			statusEmoji(t.Status),
			t.ID,
			html.EscapeString(t.Name),
			html.EscapeString(string(t.Status)),
			html.EscapeString(t.InstanceSpec.Profile),
			t.AttemptCount,
			html.EscapeString(nextStr),
			t.ID,
		)
	}

	var nav []string
	if page > 1 {
		nav = append(nav, fmt.Sprintf("⬅️ 上一页 /list_%d", page-1))
	}
	nav = append(nav, fmt.Sprintf("🔄 刷新 /list_%d", page))
	if page < totalPages {
		nav = append(nav, fmt.Sprintf("下一页 /list_%d ➡️", page+1))
	}
	sb.WriteString(strings.Join(nav, " · "))
	sb.WriteString("\n\n➕ 新建任务：/new\n🏠 返回主菜单：/start")

	b.sendHTML(ctx, chatID, sb.String())
}

func (b *Bot) renderTaskDetail(ctx context.Context, chatID int64, taskID int64, notice string) {
	t, err := b.store.GetTask(ctx, taskID)
	if err != nil {
		b.sendHTML(ctx, chatID, "❌ 任务不存在或已被删除。\n\n📋 返回列表：/list")
		return
	}

	var sb strings.Builder
	if notice != "" {
		sb.WriteString(html.EscapeString(notice))
		sb.WriteString("\n\n")
	}
	sb.WriteString(FormatTaskDetail(t, b.loc))
	sb.WriteString("\n<b>可执行操作：</b>\n")

	switch t.Status {
	case store.StatusActive:
		fmt.Fprintf(&sb, "⏸ 暂停：/pause_%d   ⚡ 立即尝试：/run_%d\n", t.ID, t.ID)
	case store.StatusPaused:
		fmt.Fprintf(&sb, "▶️ 恢复：/resume_%d   ⚡ 立即尝试：/run_%d\n", t.ID, t.ID)
	}
	fmt.Fprintf(&sb, "📋 克隆：/clone_%d   🔄 刷新：/task_%d\n", t.ID, t.ID)
	fmt.Fprintf(&sb, "🗑 删除：/del_%d   ⬅️ 任务列表：/list", t.ID)

	b.sendHTML(ctx, chatID, sb.String())
}

// FormatTaskDetail renders the detailed HTML description of a task.
func FormatTaskDetail(t *store.Task, loc *time.Location) string {
	if loc == nil {
		loc = time.Local
	}
	spec := t.InstanceSpec
	shapeDesc := spec.Shape
	if oci.IsFlexShape(spec.Shape) {
		shapeDesc = fmt.Sprintf("%s (%.0fC / %.0fG)", spec.Shape, spec.OCPUs, spec.MemoryInGBs)
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "%s <b>任务 #%d — %s</b>\n\n", statusEmoji(t.Status), t.ID, html.EscapeString(t.Name))
	fmt.Fprintf(&sb, "• <b>状态：</b><code>%s</code>\n", html.EscapeString(string(t.Status)))
	fmt.Fprintf(&sb, "• <b>Profile：</b><code>%s</code>\n", html.EscapeString(spec.Profile))
	fmt.Fprintf(&sb, "• <b>规格：</b><code>%s</code> | 引导卷 %d GB\n", html.EscapeString(shapeDesc), spec.BootVolumeSizeGB)
	fmt.Fprintf(&sb, "• <b>可用区：</b><code>%s</code>\n", html.EscapeString(strings.Join(spec.AvailabilityDomains, ", ")))
	fmt.Fprintf(&sb, "• <b>定时策略：</b>%s\n", html.EscapeString(formatScheduleSummary(t.ScheduleSpec, loc)))
	fmt.Fprintf(&sb, "• <b>已尝试：</b>%d 次", t.AttemptCount)
	if t.ScheduleSpec.MaxAttempts > 0 {
		fmt.Fprintf(&sb, " / 上限 %d 次", t.ScheduleSpec.MaxAttempts)
	}
	sb.WriteByte('\n')

	if t.NextRunAt != nil && t.Status == store.StatusActive {
		fmt.Fprintf(&sb, "• <b>下次执行：</b>%s\n", html.EscapeString(t.NextRunAt.In(loc).Format("2006-01-02 15:04:05")))
	}
	if t.LastAttemptAt != nil {
		fmt.Fprintf(&sb, "• <b>上次尝试：</b>%s\n", html.EscapeString(t.LastAttemptAt.In(loc).Format("2006-01-02 15:04:05")))
	}
	if t.LastError != "" {
		errText := t.LastError
		if len(errText) > 280 {
			errText = errText[:277] + "..."
		}
		fmt.Fprintf(&sb, "• <b>最近错误：</b><code>%s</code>\n", html.EscapeString(errText))
	}
	if t.Status == store.StatusSucceeded && t.LaunchedInstanceID != "" {
		sb.WriteString("\n🎉 <b>开机结果：</b>\n")
		fmt.Fprintf(&sb, "• <b>实例 OCID：</b><code>%s</code>\n", html.EscapeString(t.LaunchedInstanceID))
		fmt.Fprintf(&sb, "• <b>可用区：</b><code>%s</code>\n", html.EscapeString(t.LaunchedAD))
		if t.LaunchedPublicIP != "" {
			fmt.Fprintf(&sb, "• <b>公网 IP：</b><code>%s</code>\n", html.EscapeString(t.LaunchedPublicIP))
		}
		if t.LaunchedIPv6 != "" {
			fmt.Fprintf(&sb, "• <b>IPv6：</b><code>%s</code>\n", html.EscapeString(t.LaunchedIPv6))
		}
		if t.LaunchedPrivateIP != "" {
			fmt.Fprintf(&sb, "• <b>私网 IP：</b><code>%s</code>\n", html.EscapeString(t.LaunchedPrivateIP))
		}
	}
	return sb.String()
}

func formatScheduleSummary(s store.ScheduleSpec, loc *time.Location) string {
	if loc == nil {
		loc = time.Local
	}
	var parts []string
	switch s.Type {
	case store.ScheduleInterval:
		txt := "每 " + formatDurationHuman(s.IntervalSec)
		if s.JitterSec > 0 {
			txt += fmt.Sprintf(" (+0~%s 抖动)", formatDurationHuman(s.JitterSec))
		}
		parts = append(parts, txt)
	case store.ScheduleCron:
		parts = append(parts, "Cron: "+s.CronExpr)
	}
	if s.StartAt != nil {
		parts = append(parts, "开始 "+s.StartAt.In(loc).Format("01-02 15:04"))
	}
	if s.EndAt != nil {
		parts = append(parts, "截止 "+s.EndAt.In(loc).Format("01-02 15:04"))
	}
	if s.MaxAttempts > 0 {
		parts = append(parts, fmt.Sprintf("最多 %d 次", s.MaxAttempts))
	}
	return strings.Join(parts, " | ")
}

func formatDurationHuman(sec int) string {
	if sec <= 0 {
		return "0 秒"
	}
	if sec%60 == 0 {
		return fmt.Sprintf("%d 分钟", sec/60)
	}
	if sec < 60 {
		return fmt.Sprintf("%d 秒", sec)
	}
	return fmt.Sprintf("%d 分 %d 秒", sec/60, sec%60)
}

func formatRelativeOrClock(t time.Time, loc *time.Location) string {
	d := time.Until(t)
	if d <= 0 {
		return "即将执行"
	}
	if d < time.Minute {
		return fmt.Sprintf("%ds 后", int(d.Seconds())+1)
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm 后", int(d.Minutes()))
	}
	return t.In(loc).Format("01-02 15:04")
}

func statusEmoji(st store.TaskStatus) string {
	switch st {
	case store.StatusActive:
		return "🟢"
	case store.StatusPaused:
		return "⏸"
	case store.StatusSucceeded:
		return "✅"
	case store.StatusExpired:
		return "⌛"
	default:
		return "❔"
	}
}

func shortenOCID(ocid string) string {
	if len(ocid) <= 28 {
		return ocid
	}
	return ocid[:16] + "..." + ocid[len(ocid)-10:]
}

func (b *Bot) sendPlain(ctx context.Context, chatID int64, text string) {
	if b.api == nil {
		return
	}
	if _, err := b.api.SendMessage(ctx, &tgbot.SendMessageParams{
		ChatID: chatID,
		Text:   text,
	}); err != nil {
		b.logger.Warn("failed to send telegram message", "chat_id", chatID, "error", err)
	}
}

func (b *Bot) sendHTML(ctx context.Context, chatID int64, text string) int {
	if b.api == nil {
		return 0
	}
	msg, err := b.api.SendMessage(ctx, &tgbot.SendMessageParams{
		ChatID:    chatID,
		Text:      text,
		ParseMode: models.ParseModeHTML,
	})
	if err != nil {
		b.logger.Warn("failed to send telegram html message", "chat_id", chatID, "error", err)
		return 0
	}
	if msg == nil {
		return 0
	}
	return msg.ID
}

func (b *Bot) editOrSendHTML(ctx context.Context, chatID int64, msgID int, text string) {
	if b.api == nil {
		return
	}
	if msgID > 0 {
		_, err := b.api.EditMessageText(ctx, &tgbot.EditMessageTextParams{
			ChatID:    chatID,
			MessageID: msgID,
			Text:      text,
			ParseMode: models.ParseModeHTML,
		})
		if err == nil {
			return
		}
	}
	b.sendHTML(ctx, chatID, text)
}
