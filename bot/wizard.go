package bot

import (
	"context"
	"fmt"
	"html"
	"strconv"
	"strings"
	"time"

	"github.com/inefficientworker/autora/oci"
	"github.com/inefficientworker/autora/scheduler"
	"github.com/inefficientworker/autora/store"

	"github.com/go-telegram/bot/models"
	"github.com/robfig/cron/v3"
)

const wizardSessionTTL = 30 * time.Minute

type wizardStep int

const (
	stepProfile wizardStep = iota + 1
	stepShape
	stepCustomShape
	stepCustomOCPU
	stepCustomMem
	stepCustomBoot
	stepAD
	stepSubnet
	stepManualSubnet
	stepImage
	stepManualImage
	stepName
	stepSSH
	stepScheduleType
	stepInterval
	stepCronExpr
	stepAdvanced
	stepAdvJitter
	stepAdvStart
	stepAdvEnd
	stepAdvMax
	stepConfirm
)

type shapePreset struct {
	Key        string
	Label      string
	ShortTag   string
	Shape      string
	OCPUs      float32
	MemoryGBs  float32
	BootSizeGB int64
}

var shapePresets = []shapePreset{
	{Key: "a1_4_24", Label: "A1.Flex 4C / 24G / 50G", ShortTag: "a1-4c24g", Shape: "VM.Standard.A1.Flex", OCPUs: 4, MemoryGBs: 24, BootSizeGB: 50},
	{Key: "a1_2_12", Label: "A1.Flex 2C / 12G / 50G", ShortTag: "a1-2c12g", Shape: "VM.Standard.A1.Flex", OCPUs: 2, MemoryGBs: 12, BootSizeGB: 50},
	{Key: "a1_1_6", Label: "A1.Flex 1C / 6G / 50G", ShortTag: "a1-1c6g", Shape: "VM.Standard.A1.Flex", OCPUs: 1, MemoryGBs: 6, BootSizeGB: 50},
	{Key: "e2_micro", Label: "E2.1.Micro 1C / 1G / 50G", ShortTag: "e2-micro", Shape: "VM.Standard.E2.1.Micro", OCPUs: 1, MemoryGBs: 1, BootSizeGB: 50},
}

type wizardSession struct {
	UserID       int64
	ChatID       int64
	Step         wizardStep
	UpdatedAt    time.Time
	TaskName     string
	InstanceSpec store.InstanceSpec
	ScheduleSpec store.ScheduleSpec

	ProfileDefaults    oci.ProfileDefaults
	DiscoveredProfiles []string
	DiscoveredADs      []string
	DiscoveredSubs     []oci.SubnetInfo
	DiscoveredImgs     []oci.ImageInfo
}

func (b *Bot) getSession(userID int64) (*wizardSession, bool) {
	b.wizMu.Lock()
	defer b.wizMu.Unlock()
	sess, ok := b.sessions[userID]
	if !ok {
		return nil, false
	}
	if time.Since(sess.UpdatedAt) > wizardSessionTTL {
		delete(b.sessions, userID)
		return nil, false
	}
	sess.UpdatedAt = time.Now()
	return sess, true
}

func (b *Bot) setSession(sess *wizardSession) {
	b.wizMu.Lock()
	defer b.wizMu.Unlock()
	sess.UpdatedAt = time.Now()
	b.sessions[sess.UserID] = sess
}

func (b *Bot) deleteSession(userID int64) bool {
	b.wizMu.Lock()
	defer b.wizMu.Unlock()
	_, existed := b.sessions[userID]
	delete(b.sessions, userID)
	return existed
}

func (b *Bot) cleanupExpiredSessions() {
	b.wizMu.Lock()
	defer b.wizMu.Unlock()
	now := time.Now()
	for uid, sess := range b.sessions {
		if now.Sub(sess.UpdatedAt) > wizardSessionTTL {
			delete(b.sessions, uid)
		}
	}
}

func (b *Bot) startNewWizard(ctx context.Context, userID, chatID int64) {
	profiles := b.oci.Profiles()
	if len(profiles) == 0 {
		b.sendPlain(ctx, chatID, "未配置任何 OCI Profile，请先检查配置文件。")
		return
	}

	sess := &wizardSession{
		UserID: userID,
		ChatID: chatID,
		Step:   stepProfile,
		InstanceSpec: store.InstanceSpec{
			AssignPublicIP: true,
		},
		ScheduleSpec: store.ScheduleSpec{
			Type:        store.ScheduleInterval,
			IntervalSec: 60,
		},
		DiscoveredProfiles: append([]string(nil), profiles...),
	}
	b.setSession(sess)

	var sb strings.Builder
	sb.WriteString("🆕 <b>创建定时开机任务 (1/7)</b>\n\n请选择要使用的 <b>OCI Profile</b>：\n\n")
	for i, name := range profiles {
		label := html.EscapeString(name)
		if defs, err := b.oci.ProfileDefaults(name); err == nil && defs.Region != "" {
			label = fmt.Sprintf("%s (<code>%s</code>)", html.EscapeString(name), html.EscapeString(defs.Region))
		}
		fmt.Fprintf(&sb, "• %s — /prof_%d\n", label, i+1)
	}
	sb.WriteString("\n❌ 取消向导：/cancel")

	b.sendHTML(ctx, chatID, sb.String())
}

func (b *Bot) startCloneWizard(ctx context.Context, userID, chatID int64, src *store.Task) {
	specCopy := src.InstanceSpec
	specCopy.AvailabilityDomains = append([]string(nil), src.InstanceSpec.AvailabilityDomains...)
	schedCopy := src.ScheduleSpec

	defs, _ := b.oci.ProfileDefaults(specCopy.Profile)
	sess := &wizardSession{
		UserID:          userID,
		ChatID:          chatID,
		Step:            stepConfirm,
		TaskName:        src.Name + "-copy",
		InstanceSpec:    specCopy,
		ScheduleSpec:    schedCopy,
		ProfileDefaults: defs,
	}
	sess.InstanceSpec.DisplayName = sess.TaskName
	b.setSession(sess)
	b.renderConfirmStep(ctx, chatID, sess)
}

func hasPositiveIntSuffix(cmd, prefix string) bool {
	if !strings.HasPrefix(cmd, prefix) {
		return false
	}
	n, err := strconv.Atoi(strings.TrimPrefix(cmd, prefix))
	return err == nil && n > 0
}

func hasValidIntervalSuffix(cmd, prefix string) bool {
	if !strings.HasPrefix(cmd, prefix) {
		return false
	}
	_, err := ParseIntervalInput(strings.TrimPrefix(cmd, prefix))
	return err == nil
}

func isWizardCommand(cmd string) bool {
	switch cmd {
	case "/shape_custom",
		"/ad_all",
		"/sub_default", "/sub_manual",
		"/img_manual",
		"/name_default",
		"/ssh_default", "/ssh_skip",
		"/sched_interval", "/sched_cron",
		"/adv_jitter", "/adv_start", "/adv_end", "/adv_max", "/adv_done",
		"/confirm", "/edit_name", "/edit_sched", "/toggle_ipv6":
		return true
	}
	return hasPositiveIntSuffix(cmd, "/prof_") ||
		hasPositiveIntSuffix(cmd, "/shape_") ||
		hasPositiveIntSuffix(cmd, "/ad_") ||
		hasPositiveIntSuffix(cmd, "/sub_") ||
		hasPositiveIntSuffix(cmd, "/img_") ||
		hasValidIntervalSuffix(cmd, "/int_")
}

func (b *Bot) handleWizardCommand(ctx context.Context, msg *models.Message, cmd string) bool {
	if !isWizardCommand(cmd) {
		return false
	}

	userID := msg.From.ID
	chatID := msg.Chat.ID

	sess, ok := b.getSession(userID)
	if !ok {
		b.sendHTML(ctx, chatID, "向导会话已过期或不存在，请点击 /new 重新开始。")
		return true
	}

	switch {
	case hasPositiveIntSuffix(cmd, "/prof_"):
		if sess.Step != stepProfile {
			b.sendStepMismatch(ctx, chatID)
			return true
		}
		idx, _ := strconv.Atoi(strings.TrimPrefix(cmd, "/prof_"))
		if idx < 1 || idx > len(sess.DiscoveredProfiles) {
			b.sendHTML(ctx, chatID, "❌ Profile 编号无效，请点击上方选项，或点击 /cancel 取消向导。")
			return true
		}
		profName := sess.DiscoveredProfiles[idx-1]
		defs, err := b.oci.ProfileDefaults(profName)
		if err != nil {
			b.sendHTML(ctx, chatID, "❌ Profile 无效："+html.EscapeString(err.Error())+"\n请重新选择，或点击 /cancel 取消。")
			return true
		}
		sess.InstanceSpec.Profile = profName
		sess.InstanceSpec.CompartmentOCID = defs.CompartmentOCID
		sess.InstanceSpec.SSHAuthorizedKeys = defs.DefaultSSHAuthorizedKeys
		sess.ProfileDefaults = defs
		sess.Step = stepShape
		b.setSession(sess)
		b.renderShapeStep(ctx, chatID, sess)
		return true

	case cmd == "/shape_custom":
		if sess.Step != stepShape {
			b.sendStepMismatch(ctx, chatID)
			return true
		}
		sess.Step = stepCustomShape
		b.setSession(sess)
		b.sendHTML(ctx, chatID,
			"✍️ 请输入自定义 <b>Shape 名称</b>（例如 <code>VM.Standard.A1.Flex</code> 或 <code>VM.Standard.E2.1.Micro</code>）：\n\n❌ 取消：/cancel")
		return true

	case hasPositiveIntSuffix(cmd, "/shape_"):
		if sess.Step != stepShape {
			b.sendStepMismatch(ctx, chatID)
			return true
		}
		idx, _ := strconv.Atoi(strings.TrimPrefix(cmd, "/shape_"))
		if idx < 1 || idx > len(shapePresets) {
			b.sendHTML(ctx, chatID, "❌ 规格编号无效，请点击上方选项，或点击 /cancel 取消向导。")
			return true
		}
		preset := shapePresets[idx-1]
		sess.InstanceSpec.Shape = preset.Shape
		sess.InstanceSpec.OCPUs = preset.OCPUs
		sess.InstanceSpec.MemoryInGBs = preset.MemoryGBs
		sess.InstanceSpec.BootVolumeSizeGB = preset.BootSizeGB
		sess.TaskName = fmt.Sprintf("%s-%s", sess.InstanceSpec.Profile, preset.ShortTag)
		sess.Step = stepAD
		b.setSession(sess)
		b.loadAndRenderADStep(ctx, chatID, sess)
		return true

	case cmd == "/ad_all":
		if sess.Step != stepAD {
			b.sendStepMismatch(ctx, chatID)
			return true
		}
		if len(sess.DiscoveredADs) == 0 {
			b.sendHTML(ctx, chatID, "❌ 未找到可用区，请点击 /cancel 后重试。")
			return true
		}
		sess.InstanceSpec.AvailabilityDomains = append([]string(nil), sess.DiscoveredADs...)
		sess.Step = stepSubnet
		b.setSession(sess)
		b.loadAndRenderSubnetStep(ctx, chatID, sess)
		return true

	case hasPositiveIntSuffix(cmd, "/ad_"):
		if sess.Step != stepAD {
			b.sendStepMismatch(ctx, chatID)
			return true
		}
		idx, _ := strconv.Atoi(strings.TrimPrefix(cmd, "/ad_"))
		if idx < 1 || idx > len(sess.DiscoveredADs) {
			b.sendHTML(ctx, chatID, "❌ 可用区编号无效，请点击上方选项，或点击 /cancel 取消向导。")
			return true
		}
		sess.InstanceSpec.AvailabilityDomains = []string{sess.DiscoveredADs[idx-1]}
		sess.Step = stepSubnet
		b.setSession(sess)
		b.loadAndRenderSubnetStep(ctx, chatID, sess)
		return true

	case cmd == "/sub_default":
		if sess.Step != stepSubnet {
			b.sendStepMismatch(ctx, chatID)
			return true
		}
		if sess.ProfileDefaults.DefaultSubnetOCID == "" {
			b.sendHTML(ctx, chatID, "❌ 当前 Profile 未配置默认子网，请选择其他子网或点击 /sub_manual 手动输入。")
			return true
		}
		sess.InstanceSpec.SubnetOCID = sess.ProfileDefaults.DefaultSubnetOCID
		for _, sub := range sess.DiscoveredSubs {
			if sub.ID == sess.ProfileDefaults.DefaultSubnetOCID {
				sess.InstanceSpec.AssignPublicIP = sub.Public
				sess.InstanceSpec.AssignIPv6 = sub.IPv6Enabled
				break
			}
		}
		sess.Step = stepImage
		b.setSession(sess)
		b.loadAndRenderImageStep(ctx, chatID, sess)
		return true

	case cmd == "/sub_manual":
		if sess.Step != stepSubnet {
			b.sendStepMismatch(ctx, chatID)
			return true
		}
		sess.Step = stepManualSubnet
		b.setSession(sess)
		b.sendHTML(ctx, chatID, "✍️ 请直接发送目标 <b>Subnet OCID</b>：\n\n❌ 取消：/cancel")
		return true

	case hasPositiveIntSuffix(cmd, "/sub_"):
		if sess.Step != stepSubnet {
			b.sendStepMismatch(ctx, chatID)
			return true
		}
		idx, _ := strconv.Atoi(strings.TrimPrefix(cmd, "/sub_"))
		limit := min(8, len(sess.DiscoveredSubs))
		if idx < 1 || idx > limit {
			b.sendHTML(ctx, chatID, "❌ 子网编号无效，请点击上方选项，或点击 /cancel 取消向导。")
			return true
		}
		sub := sess.DiscoveredSubs[idx-1]
		sess.InstanceSpec.SubnetOCID = sub.ID
		sess.InstanceSpec.AssignPublicIP = sub.Public
		sess.InstanceSpec.AssignIPv6 = sub.IPv6Enabled
		sess.Step = stepImage
		b.setSession(sess)
		b.loadAndRenderImageStep(ctx, chatID, sess)
		return true

	case cmd == "/img_manual":
		if sess.Step != stepImage {
			b.sendStepMismatch(ctx, chatID)
			return true
		}
		sess.Step = stepManualImage
		b.setSession(sess)
		b.sendHTML(ctx, chatID, "✍️ 请直接发送目标 <b>Image OCID</b>：\n\n❌ 取消：/cancel")
		return true

	case hasPositiveIntSuffix(cmd, "/img_"):
		if sess.Step != stepImage {
			b.sendStepMismatch(ctx, chatID)
			return true
		}
		idx, _ := strconv.Atoi(strings.TrimPrefix(cmd, "/img_"))
		if idx < 1 || idx > len(sess.DiscoveredImgs) {
			b.sendHTML(ctx, chatID, "❌ 镜像编号无效，请点击上方选项，或点击 /cancel 取消向导。")
			return true
		}
		sess.InstanceSpec.ImageOCID = sess.DiscoveredImgs[idx-1].ID
		sess.Step = stepName
		b.setSession(sess)
		b.renderNameStep(ctx, chatID, sess)
		return true

	case cmd == "/name_default":
		if sess.Step != stepName {
			b.sendStepMismatch(ctx, chatID)
			return true
		}
		if sess.TaskName == "" {
			sess.TaskName = defaultTaskName(sess)
		}
		sess.InstanceSpec.DisplayName = sess.TaskName
		sess.Step = stepSSH
		b.setSession(sess)
		b.renderSSHStep(ctx, chatID, sess)
		return true

	case cmd == "/ssh_default":
		if sess.Step != stepSSH {
			b.sendStepMismatch(ctx, chatID)
			return true
		}
		if sess.ProfileDefaults.DefaultSSHAuthorizedKeys == "" {
			b.sendHTML(ctx, chatID, "❌ 当前 Profile 未配置默认 SSH 公钥，请直接发送公钥或点击 /ssh_skip 跳过。")
			return true
		}
		sess.InstanceSpec.SSHAuthorizedKeys = sess.ProfileDefaults.DefaultSSHAuthorizedKeys
		sess.Step = stepScheduleType
		b.setSession(sess)
		b.renderScheduleTypeStep(ctx, chatID)
		return true

	case cmd == "/ssh_skip":
		if sess.Step != stepSSH {
			b.sendStepMismatch(ctx, chatID)
			return true
		}
		sess.InstanceSpec.SSHAuthorizedKeys = ""
		sess.Step = stepScheduleType
		b.setSession(sess)
		b.renderScheduleTypeStep(ctx, chatID)
		return true

	case cmd == "/sched_interval":
		if sess.Step != stepScheduleType {
			b.sendStepMismatch(ctx, chatID)
			return true
		}
		sess.ScheduleSpec.Type = store.ScheduleInterval
		sess.ScheduleSpec.CronExpr = ""
		sess.Step = stepInterval
		b.setSession(sess)
		b.renderIntervalStep(ctx, chatID)
		return true

	case cmd == "/sched_cron":
		if sess.Step != stepScheduleType {
			b.sendStepMismatch(ctx, chatID)
			return true
		}
		sess.ScheduleSpec.Type = store.ScheduleCron
		sess.ScheduleSpec.IntervalSec = 0
		sess.Step = stepCronExpr
		b.setSession(sess)
		b.sendHTML(ctx, chatID,
			"🗓 请输入标准 <b>5 段 Cron 表达式</b>（时区：<code>"+html.EscapeString(b.loc.String())+"</code>）\n例如：\n• <code>*/5 * * * *</code> （每 5 分钟）\n• <code>0 */2 * * *</code> （每 2 小时）\n• <code>30 8 * * *</code> （每天 08:30）\n\n❌ 取消：/cancel")
		return true

	case hasValidIntervalSuffix(cmd, "/int_"):
		if sess.Step != stepInterval {
			b.sendStepMismatch(ctx, chatID)
			return true
		}
		sec, err := ParseIntervalInput(strings.TrimPrefix(cmd, "/int_"))
		if err != nil {
			b.sendHTML(ctx, chatID, "❌ 重试间隔无效，请重新选择或直接发送分钟数。")
			return true
		}
		sess.ScheduleSpec.Type = store.ScheduleInterval
		sess.ScheduleSpec.IntervalSec = sec
		sess.Step = stepAdvanced
		b.setSession(sess)
		b.renderAdvancedStep(ctx, chatID, sess)
		return true

	case cmd == "/adv_jitter":
		if sess.Step != stepAdvanced {
			b.sendStepMismatch(ctx, chatID)
			return true
		}
		if sess.ScheduleSpec.Type != store.ScheduleInterval {
			b.sendHTML(ctx, chatID, "❌ 仅固定间隔模式支持随机抖动。")
			return true
		}
		sess.Step = stepAdvJitter
		b.setSession(sess)
		b.sendHTML(ctx, chatID, "🎲 请输入最大随机抖动时长（纯数字默认按<b>分钟</b>，例如 <code>1</code>、<code>2</code>、<code>30s</code>，输入 <code>0</code> 关闭抖动）：\n\n❌ 取消：/cancel")
		return true

	case cmd == "/adv_start":
		if sess.Step != stepAdvanced {
			b.sendStepMismatch(ctx, chatID)
			return true
		}
		sess.Step = stepAdvStart
		b.setSession(sess)
		b.sendHTML(ctx, chatID,
			"🕐 请输入<b>开始时间</b>（时区 <code>"+html.EscapeString(b.loc.String())+"</code>）\n支持格式：<code>2026-12-02 22:00</code>、<code>+30m</code>、<code>+2h</code>，或输入 <code>none</code> 清除：\n\n❌ 取消：/cancel")
		return true

	case cmd == "/adv_end":
		if sess.Step != stepAdvanced {
			b.sendStepMismatch(ctx, chatID)
			return true
		}
		sess.Step = stepAdvEnd
		b.setSession(sess)
		b.sendHTML(ctx, chatID,
			"🛑 请输入<b>截止时间</b>（时区 <code>"+html.EscapeString(b.loc.String())+"</code>）\n支持格式：<code>2026-12-03 08:00</code>、<code>+12h</code>、<code>+3d</code>，或输入 <code>none</code> 清除：\n\n❌ 取消：/cancel")
		return true

	case cmd == "/adv_max":
		if sess.Step != stepAdvanced {
			b.sendStepMismatch(ctx, chatID)
			return true
		}
		sess.Step = stepAdvMax
		b.setSession(sess)
		b.sendHTML(ctx, chatID, "🔢 请输入<b>最大尝试次数</b>（正整数，输入 <code>0</code> 表示无限制）：\n\n❌ 取消：/cancel")
		return true

	case cmd == "/adv_done":
		if sess.Step != stepAdvanced {
			b.sendStepMismatch(ctx, chatID)
			return true
		}
		sess.Step = stepConfirm
		b.setSession(sess)
		b.renderConfirmStep(ctx, chatID, sess)
		return true

	case cmd == "/edit_name":
		if sess.Step != stepConfirm {
			b.sendStepMismatch(ctx, chatID)
			return true
		}
		sess.Step = stepName
		b.setSession(sess)
		b.renderNameStep(ctx, chatID, sess)
		return true

	case cmd == "/edit_sched":
		if sess.Step != stepConfirm {
			b.sendStepMismatch(ctx, chatID)
			return true
		}
		sess.Step = stepScheduleType
		b.setSession(sess)
		b.renderScheduleTypeStep(ctx, chatID)
		return true

	case cmd == "/toggle_ipv6":
		if sess.Step != stepConfirm {
			b.sendStepMismatch(ctx, chatID)
			return true
		}
		sess.InstanceSpec.AssignIPv6 = !sess.InstanceSpec.AssignIPv6
		b.setSession(sess)
		b.renderConfirmStep(ctx, chatID, sess)
		return true

	case cmd == "/confirm":
		if sess.Step != stepConfirm {
			b.sendStepMismatch(ctx, chatID)
			return true
		}
		b.finalizeWizardTask(ctx, chatID, sess)
		return true
	}

	return false
}

func (b *Bot) sendStepMismatch(ctx context.Context, chatID int64) {
	b.sendHTML(ctx, chatID, "⚠️ 该选项属于其他步骤，已忽略。请继续当前步骤，或点击 /cancel 取消向导。")
}

func (b *Bot) handleWizardText(ctx context.Context, msg *models.Message, sess *wizardSession) {
	text := strings.TrimSpace(msg.Text)
	chatID := msg.Chat.ID

	switch sess.Step {
	case stepCustomShape:
		if text == "" {
			b.sendPlain(ctx, chatID, "Shape 名称不能为空，请重新输入：")
			return
		}
		sess.InstanceSpec.Shape = text
		if oci.IsFlexShape(text) {
			sess.Step = stepCustomOCPU
			b.setSession(sess)
			b.sendHTML(ctx, chatID, "请输入 <b>OCPU 数量</b>（例如 <code>4</code> 或 <code>1</code>）：\n\n❌ 取消：/cancel")
		} else {
			sess.InstanceSpec.OCPUs = 0
			sess.InstanceSpec.MemoryInGBs = 0
			sess.Step = stepCustomBoot
			b.setSession(sess)
			b.sendHTML(ctx, chatID, "请输入 <b>Boot Volume 大小 (GB)</b>（最小 50，直接输入 <code>50</code>）：\n\n❌ 取消：/cancel")
		}

	case stepCustomOCPU:
		val, err := strconv.ParseFloat(text, 32)
		if err != nil || val <= 0 {
			b.sendPlain(ctx, chatID, "请输入有效的正数 OCPU（例如 4）：")
			return
		}
		sess.InstanceSpec.OCPUs = float32(val)
		sess.Step = stepCustomMem
		b.setSession(sess)
		b.sendHTML(ctx, chatID, "请输入 <b>内存大小 (GB)</b>（例如 <code>24</code>）：\n\n❌ 取消：/cancel")

	case stepCustomMem:
		val, err := strconv.ParseFloat(text, 32)
		if err != nil || val <= 0 {
			b.sendPlain(ctx, chatID, "请输入有效的正数内存 GB（例如 24）：")
			return
		}
		sess.InstanceSpec.MemoryInGBs = float32(val)
		sess.Step = stepCustomBoot
		b.setSession(sess)
		b.sendHTML(ctx, chatID, "请输入 <b>Boot Volume 大小 (GB)</b>（最小 50，例如 <code>50</code>）：\n\n❌ 取消：/cancel")

	case stepCustomBoot:
		gb, err := strconv.ParseInt(text, 10, 64)
		if err != nil || gb < 50 {
			b.sendPlain(ctx, chatID, "Boot Volume 大小必须为 >= 50 的整数（GB）：")
			return
		}
		sess.InstanceSpec.BootVolumeSizeGB = gb
		sess.TaskName = defaultTaskName(sess)
		sess.Step = stepAD
		b.setSession(sess)
		b.loadAndRenderADStep(ctx, chatID, sess)

	case stepManualSubnet:
		if !strings.HasPrefix(text, "ocid1.") {
			b.sendPlain(ctx, chatID, "Subnet OCID 格式无效（应以 ocid1. 开头），请重新输入：")
			return
		}
		sess.InstanceSpec.SubnetOCID = text
		sess.Step = stepImage
		b.setSession(sess)
		b.loadAndRenderImageStep(ctx, chatID, sess)

	case stepManualImage:
		if !strings.HasPrefix(text, "ocid1.") {
			b.sendPlain(ctx, chatID, "Image OCID 格式无效（应以 ocid1. 开头），请重新输入：")
			return
		}
		sess.InstanceSpec.ImageOCID = text
		sess.Step = stepName
		b.setSession(sess)
		b.renderNameStep(ctx, chatID, sess)

	case stepName:
		if text == "" {
			b.sendPlain(ctx, chatID, "任务名称不能为空，请重新输入：")
			return
		}
		sess.TaskName = text
		sess.InstanceSpec.DisplayName = text
		sess.Step = stepSSH
		b.setSession(sess)
		b.renderSSHStep(ctx, chatID, sess)

	case stepSSH:
		sess.InstanceSpec.SSHAuthorizedKeys = text
		sess.Step = stepScheduleType
		b.setSession(sess)
		b.renderScheduleTypeStep(ctx, chatID)

	case stepInterval:
		sec, err := ParseIntervalInput(text)
		if err != nil {
			b.sendPlain(ctx, chatID, "格式无效："+err.Error()+"（纯数字默认按分钟，示例：1、5、30s、1m30s）")
			return
		}
		sess.ScheduleSpec.Type = store.ScheduleInterval
		sess.ScheduleSpec.IntervalSec = sec
		sess.Step = stepAdvanced
		b.setSession(sess)
		b.renderAdvancedStep(ctx, chatID, sess)

	case stepCronExpr:
		if _, err := cron.ParseStandard(text); err != nil {
			b.sendPlain(ctx, chatID, "Cron 表达式无效（需要标准 5 段，如 */5 * * * *）："+err.Error())
			return
		}
		sess.ScheduleSpec.Type = store.ScheduleCron
		sess.ScheduleSpec.CronExpr = text
		sess.Step = stepAdvanced
		b.setSession(sess)
		b.renderAdvancedStep(ctx, chatID, sess)

	case stepAdvJitter:
		v, err := ParseJitterInput(text)
		if err != nil {
			b.sendPlain(ctx, chatID, "格式无效："+err.Error()+"（纯数字默认按分钟，示例：1、2、30s，或输入 0 关闭）")
			return
		}
		sess.ScheduleSpec.JitterSec = v
		sess.Step = stepAdvanced
		b.setSession(sess)
		b.renderAdvancedStep(ctx, chatID, sess)

	case stepAdvStart:
		t, err := ParseOptionalTime(text, time.Now(), b.loc)
		if err != nil {
			b.sendPlain(ctx, chatID, "时间格式无效："+err.Error())
			return
		}
		sess.ScheduleSpec.StartAt = t
		sess.Step = stepAdvanced
		b.setSession(sess)
		b.renderAdvancedStep(ctx, chatID, sess)

	case stepAdvEnd:
		t, err := ParseOptionalTime(text, time.Now(), b.loc)
		if err != nil {
			b.sendPlain(ctx, chatID, "时间格式无效："+err.Error())
			return
		}
		sess.ScheduleSpec.EndAt = t
		sess.Step = stepAdvanced
		b.setSession(sess)
		b.renderAdvancedStep(ctx, chatID, sess)

	case stepAdvMax:
		v, err := strconv.Atoi(text)
		if err != nil || v < 0 {
			b.sendPlain(ctx, chatID, "请输入 >= 0 的整数次数：")
			return
		}
		sess.ScheduleSpec.MaxAttempts = v
		sess.Step = stepAdvanced
		b.setSession(sess)
		b.renderAdvancedStep(ctx, chatID, sess)

	default:
		b.sendHTML(ctx, chatID, "请点击上方选项命令继续，或点击 /cancel 取消向导。")
	}
}

func (b *Bot) renderShapeStep(ctx context.Context, chatID int64, sess *wizardSession) {
	var sb strings.Builder
	fmt.Fprintf(&sb, "🆕 <b>创建定时开机任务 (2/7)</b>\nProfile: <code>%s</code>\n\n请选择<b>实例规格</b>：\n\n",
		html.EscapeString(sess.InstanceSpec.Profile))
	for i, p := range shapePresets {
		fmt.Fprintf(&sb, "• %s — /shape_%d\n", html.EscapeString(p.Label), i+1)
	}
	sb.WriteString("• ⚙️ 自定义规格 — /shape_custom\n\n❌ 取消向导：/cancel")
	b.sendHTML(ctx, chatID, sb.String())
}

func (b *Bot) loadAndRenderADStep(ctx context.Context, chatID int64, sess *wizardSession) {
	loadingID := b.sendHTML(ctx, chatID, "⏳ 正在查询可用区 (Availability Domains)...")

	queryCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	ads, err := b.oci.ListAvailabilityDomains(queryCtx, sess.InstanceSpec.Profile, sess.InstanceSpec.CompartmentOCID)
	if err != nil {
		b.editOrSendHTML(ctx, chatID, loadingID,
			"❌ 查询可用区失败："+html.EscapeString(err.Error())+"\n请点击 /new 重试。")
		b.deleteSession(sess.UserID)
		return
	}
	if len(ads) == 0 {
		b.editOrSendHTML(ctx, chatID, loadingID, "❌ 当前账号未返回任何可用区。")
		b.deleteSession(sess.UserID)
		return
	}

	sess.DiscoveredADs = ads
	b.setSession(sess)

	var sb strings.Builder
	sb.WriteString("🆕 <b>创建定时开机任务 (3/7)</b>\n\n请选择<b>目标可用区 (AD)</b>：\n\n")
	if len(ads) > 1 {
		fmt.Fprintf(&sb, "• 🔄 全部 %d 个 AD 轮询（推荐） — /ad_all\n", len(ads))
	}
	for i, ad := range ads {
		fmt.Fprintf(&sb, "• %s — /ad_%d\n", html.EscapeString(ad), i+1)
	}
	sb.WriteString("\n❌ 取消向导：/cancel")

	b.editOrSendHTML(ctx, chatID, loadingID, sb.String())
}

func (b *Bot) loadAndRenderSubnetStep(ctx context.Context, chatID int64, sess *wizardSession) {
	loadingID := b.sendHTML(ctx, chatID, "⏳ 正在查询子网 (Subnets)...")

	queryCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	subs, err := b.oci.ListSubnets(queryCtx, sess.InstanceSpec.Profile, sess.InstanceSpec.CompartmentOCID)
	if err != nil {
		subs = nil
	}
	sess.DiscoveredSubs = subs
	b.setSession(sess)

	var sb strings.Builder
	sb.WriteString("🆕 <b>创建定时开机任务 (4/7)</b>\n\n请选择<b>子网 (Subnet)</b>：\n")
	if err != nil {
		sb.WriteString("<i>(自动查询子网失败，可直接使用默认子网或手动输入)</i>\n")
	}
	sb.WriteByte('\n')

	if sess.ProfileDefaults.DefaultSubnetOCID != "" {
		sb.WriteString("• ✅ 使用配置默认子网 — /sub_default\n")
	}
	for i, sub := range subs {
		if i >= 8 {
			break
		}
		netType := "公网"
		if !sub.Public {
			netType = "私网"
		}
		if sub.IPv6Enabled {
			netType += ", IPv6"
		}
		name := sub.DisplayName
		if name == "" {
			name = shortenOCID(sub.ID)
		}
		fmt.Fprintf(&sb, "• %s (<code>%s</code>, %s) — /sub_%d\n",
			html.EscapeString(name), html.EscapeString(sub.CIDRBlock), netType, i+1)
	}
	sb.WriteString("• ✍️ 手动输入 Subnet OCID — /sub_manual\n\n❌ 取消向导：/cancel")

	b.editOrSendHTML(ctx, chatID, loadingID, sb.String())
}

func (b *Bot) loadAndRenderImageStep(ctx context.Context, chatID int64, sess *wizardSession) {
	loadingID := b.sendHTML(ctx, chatID, "⏳ 正在查询兼容系统镜像 (Images)...")

	queryCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	imgs, err := b.oci.ListImages(queryCtx, sess.InstanceSpec.Profile, sess.InstanceSpec.CompartmentOCID, sess.InstanceSpec.Shape)
	if err != nil {
		imgs = nil
	}
	sess.DiscoveredImgs = imgs
	b.setSession(sess)

	var sb strings.Builder
	fmt.Fprintf(&sb, "🆕 <b>创建定时开机任务 (5/7)</b>\nShape: <code>%s</code>\n\n请选择<b>操作系统镜像</b>：\n",
		html.EscapeString(sess.InstanceSpec.Shape))
	if err != nil {
		sb.WriteString("<i>(自动查询镜像失败，请手动输入 Image OCID)</i>\n")
	}
	sb.WriteByte('\n')

	for i, img := range imgs {
		label := img.DisplayName
		if label == "" {
			label = fmt.Sprintf("%s %s", img.OS, img.OSVersion)
		}
		if len(label) > 64 {
			label = label[:61] + "..."
		}
		fmt.Fprintf(&sb, "• %s — /img_%d\n", html.EscapeString(label), i+1)
	}
	sb.WriteString("• ✍️ 手动输入 Image OCID — /img_manual\n\n❌ 取消向导：/cancel")

	b.editOrSendHTML(ctx, chatID, loadingID, sb.String())
}

func (b *Bot) renderNameStep(ctx context.Context, chatID int64, sess *wizardSession) {
	defName := sess.TaskName
	if defName == "" {
		defName = defaultTaskName(sess)
		sess.TaskName = defName
		b.setSession(sess)
	}
	b.sendHTML(ctx, chatID, fmt.Sprintf(
		"🆕 <b>创建定时开机任务 (6/7)</b>\n\n请直接发送<b>任务/实例名称</b>，或点击使用默认名称：\n\n• ⏭️ 使用默认（<code>%s</code>） — /name_default\n\n❌ 取消向导：/cancel",
		html.EscapeString(defName),
	))
}

func (b *Bot) renderSSHStep(ctx context.Context, chatID int64, sess *wizardSession) {
	var sb strings.Builder
	hint := "当前 Profile 未配置默认 SSH 公钥。"
	if sess.ProfileDefaults.DefaultSSHAuthorizedKeys != "" {
		hint = "当前 Profile 已配置默认 SSH 公钥。"
	}
	fmt.Fprintf(&sb, "🔑 请直接发送 <b>SSH 公钥</b>文本，或点击选项：\n<i>(%s)</i>\n\n", hint)
	if sess.ProfileDefaults.DefaultSSHAuthorizedKeys != "" {
		sb.WriteString("• ✅ 使用 Profile 默认 SSH 公钥 — /ssh_default\n")
	}
	sb.WriteString("• ⏭️ 跳过（不注入 SSH 公钥） — /ssh_skip\n\n❌ 取消向导：/cancel")
	b.sendHTML(ctx, chatID, sb.String())
}

func (b *Bot) renderScheduleTypeStep(ctx context.Context, chatID int64) {
	b.sendHTML(ctx, chatID,
		"🆕 <b>创建定时开机任务 (7/7)</b>\n\n请选择<b>定时触发模式</b>：\n\n"+
			"• ⏱ 固定间隔 — /sched_interval\n"+
			"• 🗓 Cron 表达式 — /sched_cron\n\n"+
			"❌ 取消向导：/cancel")
}

func (b *Bot) renderIntervalStep(ctx context.Context, chatID int64) {
	b.sendHTML(ctx, chatID,
		"⏱ 请点击选择<b>重试间隔</b>，或直接发送时长（纯数字默认按<b>分钟</b>，例如 <code>2</code>、<code>5</code>、<code>30s</code>、<code>1m30s</code>）：\n\n"+
			"• 1 分钟 — /int_1m\n"+
			"• 3 分钟 — /int_3m\n"+
			"• 5 分钟 — /int_5m\n"+
			"• 10 分钟 — /int_10m\n\n"+
			"❌ 取消向导：/cancel")
}

func (b *Bot) renderAdvancedStep(ctx context.Context, chatID int64, sess *wizardSession) {
	startStr := "立即"
	if sess.ScheduleSpec.StartAt != nil {
		startStr = sess.ScheduleSpec.StartAt.In(b.loc).Format("01-02 15:04")
	}
	endStr := "无"
	if sess.ScheduleSpec.EndAt != nil {
		endStr = sess.ScheduleSpec.EndAt.In(b.loc).Format("01-02 15:04")
	}
	maxStr := "无限"
	if sess.ScheduleSpec.MaxAttempts > 0 {
		maxStr = strconv.Itoa(sess.ScheduleSpec.MaxAttempts)
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "⚙️ <b>高级定时选项（可选）</b>\n当前策略：<code>%s</code>\n\n可直接进入确认，或点击修改选项：\n\n",
		html.EscapeString(formatScheduleSummary(sess.ScheduleSpec, b.loc)))

	if sess.ScheduleSpec.Type == store.ScheduleInterval {
		jitterStr := "关闭"
		if sess.ScheduleSpec.JitterSec > 0 {
			jitterStr = formatDurationHuman(sess.ScheduleSpec.JitterSec)
		}
		fmt.Fprintf(&sb, "• 🎲 随机抖动（当前 %s） — /adv_jitter\n", html.EscapeString(jitterStr))
	}
	fmt.Fprintf(&sb, "• 🕐 开始时间（当前 %s） — /adv_start\n", html.EscapeString(startStr))
	fmt.Fprintf(&sb, "• 🛑 截止时间（当前 %s） — /adv_end\n", html.EscapeString(endStr))
	fmt.Fprintf(&sb, "• 🔢 最大次数（当前 %s） — /adv_max\n\n", html.EscapeString(maxStr))
	sb.WriteString("➡️ 下一步：确认创建 — /adv_done\n❌ 取消向导：/cancel")

	b.sendHTML(ctx, chatID, sb.String())
}

func (b *Bot) renderConfirmStep(ctx context.Context, chatID int64, sess *wizardSession) {
	spec := sess.InstanceSpec
	sched := sess.ScheduleSpec

	shapeDesc := spec.Shape
	if oci.IsFlexShape(spec.Shape) {
		shapeDesc = fmt.Sprintf("%s (%.0f OCPU / %.0f GB)", spec.Shape, spec.OCPUs, spec.MemoryInGBs)
	}
	sshStatus := "未设置"
	if strings.TrimSpace(spec.SSHAuthorizedKeys) != "" {
		sshStatus = "已配置"
	}

	var sb strings.Builder
	sb.WriteString("📋 <b>确认创建定时开机任务</b>\n\n")
	fmt.Fprintf(&sb, "📌 <b>名称：</b>%s\n", html.EscapeString(sess.TaskName))
	fmt.Fprintf(&sb, "☁️ <b>Profile：</b><code>%s</code>\n", html.EscapeString(spec.Profile))
	fmt.Fprintf(&sb, "💻 <b>规格：</b><code>%s</code>\n", html.EscapeString(shapeDesc))
	fmt.Fprintf(&sb, "💾 <b>引导卷：</b>%d GB\n", spec.BootVolumeSizeGB)
	fmt.Fprintf(&sb, "📍 <b>可用区：</b><code>%s</code>\n", html.EscapeString(strings.Join(spec.AvailabilityDomains, ", ")))
	ipv6Status := "关闭"
	if spec.AssignIPv6 {
		ipv6Status = "开启"
	}
	fmt.Fprintf(&sb, "🌐 <b>子网：</b><code>%s</code> (公网IP: %v | IPv6: %s)\n", html.EscapeString(shortenOCID(spec.SubnetOCID)), spec.AssignPublicIP, ipv6Status)
	fmt.Fprintf(&sb, "💿 <b>镜像：</b><code>%s</code>\n", html.EscapeString(shortenOCID(spec.ImageOCID)))
	fmt.Fprintf(&sb, "🔑 <b>SSH 公钥：</b>%s\n", sshStatus)
	fmt.Fprintf(&sb, "⏰ <b>调度：</b>%s\n\n", html.EscapeString(formatScheduleSummary(sched, b.loc)))

	sb.WriteString("✅ 确认创建并立即调度 — /confirm\n")
	sb.WriteString("✏️ 修改名称 — /edit_name   ⏱ 修改定时 — /edit_sched\n")
	sb.WriteString("🌍 切换 IPv6 — /toggle_ipv6\n")
	sb.WriteString("❌ 取消向导 — /cancel")

	b.sendHTML(ctx, chatID, sb.String())
}

func (b *Bot) finalizeWizardTask(ctx context.Context, chatID int64, sess *wizardSession) {
	if err := scheduler.ValidateSchedule(sess.ScheduleSpec); err != nil {
		b.sendHTML(ctx, chatID, "❌ 定时配置校验失败："+html.EscapeString(err.Error()))
		return
	}
	if sess.TaskName == "" {
		sess.TaskName = defaultTaskName(sess)
	}
	sess.InstanceSpec.DisplayName = sess.TaskName

	task, err := b.store.CreateTask(ctx, &store.Task{
		Name:         sess.TaskName,
		ChatID:       chatID,
		CreatedBy:    sess.UserID,
		Status:       store.StatusActive,
		InstanceSpec: sess.InstanceSpec,
		ScheduleSpec: sess.ScheduleSpec,
	})
	if err != nil {
		b.sendHTML(ctx, chatID, "❌ 保存任务失败："+html.EscapeString(err.Error()))
		return
	}
	if err := b.scheduler.AddTask(task); err != nil {
		b.sendHTML(ctx, chatID, "❌ 启动调度器失败："+html.EscapeString(err.Error()))
		return
	}
	b.deleteSession(sess.UserID)

	b.sendHTML(ctx, chatID, fmt.Sprintf(
		"✅ 任务 <b>#%d %s</b> 已创建并开始调度！\n遇到 OCI 报错将静默重试，开机成功后会第一时间通知你。\n\n🔎 查看任务详情：/task_%d\n📋 任务列表：/list",
		task.ID, html.EscapeString(task.Name), task.ID,
	))
}

// ParseIntervalInput parses bare integers as minutes or duration strings like "30s", "5m", "1m30s".
func ParseIntervalInput(input string) (int, error) {
	s := strings.TrimSpace(strings.ToLower(input))
	if s == "" {
		return 0, fmt.Errorf("empty input")
	}
	if mins, err := strconv.Atoi(s); err == nil {
		if mins <= 0 {
			return 0, fmt.Errorf("interval must be > 0")
		}
		return mins * 60, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, err
	}
	sec := int(d.Seconds())
	if sec <= 0 {
		return 0, fmt.Errorf("interval must be >= 1s")
	}
	return sec, nil
}

// ParseJitterInput parses "0"/"none"/"off" as disabled, bare integers as minutes, or duration strings like "30s", "2m".
func ParseJitterInput(input string) (int, error) {
	s := strings.TrimSpace(strings.ToLower(input))
	if s == "" || s == "0" || s == "none" || s == "off" || s == "clear" {
		return 0, nil
	}
	if mins, err := strconv.Atoi(s); err == nil {
		if mins < 0 {
			return 0, fmt.Errorf("jitter cannot be negative")
		}
		return mins * 60, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, err
	}
	if d < 0 {
		return 0, fmt.Errorf("jitter cannot be negative")
	}
	return int(d.Seconds()), nil
}

// ParseOptionalTime parses "none", relative offsets ("+30m", "+2h", "+3d"), "2006-01-02 15:04", or RFC3339.
func ParseOptionalTime(input string, now time.Time, loc *time.Location) (*time.Time, error) {
	if loc == nil {
		loc = time.Local
	}
	s := strings.TrimSpace(input)
	lower := strings.ToLower(s)
	if lower == "" || lower == "none" || lower == "clear" || lower == "0" {
		return nil, nil
	}

	if strings.HasPrefix(lower, "+") {
		rest := lower[1:]
		if before, cut := strings.CutSuffix(rest, "d"); cut {
			daysStr := before
			days, err := strconv.Atoi(daysStr)
			if err != nil || days <= 0 {
				return nil, fmt.Errorf("invalid day offset %q", s)
			}
			t := now.Add(time.Duration(days) * 24 * time.Hour).UTC()
			return &t, nil
		}
		d, err := time.ParseDuration(rest)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("invalid duration offset %q", s)
		}
		t := now.Add(d).UTC()
		return &t, nil
	}

	layouts := []string{
		time.RFC3339,
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
	}
	for _, layout := range layouts {
		if parsed, err := time.ParseInLocation(layout, s, loc); err == nil {
			u := parsed.UTC()
			return &u, nil
		}
	}
	return nil, fmt.Errorf("expected YYYY-MM-DD HH:MM, RFC3339, +2h/+3d, or none")
}

func defaultTaskName(sess *wizardSession) string {
	prof := sess.InstanceSpec.Profile
	if prof == "" {
		prof = "oci"
	}
	shapeLower := strings.ToLower(sess.InstanceSpec.Shape)
	if strings.Contains(shapeLower, "a1.flex") {
		return fmt.Sprintf("%s-a1-%.0fc%.0fg", prof, sess.InstanceSpec.OCPUs, sess.InstanceSpec.MemoryInGBs)
	}
	if strings.Contains(shapeLower, "e2.1.micro") {
		return prof + "-e2-micro"
	}
	return prof + "-vm"
}
