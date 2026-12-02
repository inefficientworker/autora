package bot

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/inefficientworker/autora/oci"
	"github.com/inefficientworker/autora/store"

	tgbot "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

type fakeTGAPI struct {
	sent   []*tgbot.SendMessageParams
	edited []*tgbot.EditMessageTextParams
}

func (f *fakeTGAPI) SendMessage(_ context.Context, params *tgbot.SendMessageParams) (*models.Message, error) {
	f.sent = append(f.sent, params)
	return &models.Message{ID: len(f.sent)}, nil
}

func (f *fakeTGAPI) EditMessageText(_ context.Context, params *tgbot.EditMessageTextParams) (*models.Message, error) {
	f.edited = append(f.edited, params)
	return &models.Message{ID: params.MessageID}, nil
}

func (f *fakeTGAPI) assertNoReplyMarkup(t *testing.T) {
	t.Helper()
	for i, p := range f.sent {
		if p.ReplyMarkup != nil {
			t.Fatalf("sent[%d] unexpectedly had ReplyMarkup: %#v", i, p.ReplyMarkup)
		}
	}
	for i, p := range f.edited {
		if p.ReplyMarkup != nil {
			t.Fatalf("edited[%d] unexpectedly had ReplyMarkup: %#v", i, p.ReplyMarkup)
		}
	}
}

type fakeOCIMgr struct {
	profiles []string
	ads      []string
	subs     []oci.SubnetInfo
	imgs     []oci.ImageInfo
}

func (f *fakeOCIMgr) Profiles() []string { return f.profiles }

func (f *fakeOCIMgr) ProfileDefaults(name string) (oci.ProfileDefaults, error) {
	return oci.ProfileDefaults{
		Name:                     name,
		Region:                   "ap-singapore-1",
		CompartmentOCID:          "ocid1.tenancy.oc1..t",
		DefaultSubnetOCID:        "ocid1.subnet.oc1..def",
		DefaultSSHAuthorizedKeys: "ssh-ed25519 AAAA default",
	}, nil
}

func (f *fakeOCIMgr) TestProfile(_ context.Context, name string) (oci.ProfileTestResult, error) {
	return oci.ProfileTestResult{Profile: name, Region: "ap-singapore-1", ADCount: len(f.ads), ADNames: f.ads}, nil
}

func (f *fakeOCIMgr) ListAvailabilityDomains(_ context.Context, _, _ string) ([]string, error) {
	return f.ads, nil
}

func (f *fakeOCIMgr) ListSubnets(_ context.Context, _, _ string) ([]oci.SubnetInfo, error) {
	return f.subs, nil
}

func (f *fakeOCIMgr) ListImages(_ context.Context, _, _, _ string) ([]oci.ImageInfo, error) {
	return f.imgs, nil
}

type fakeSched struct {
	added     []*store.Task
	paused    []int64
	resumed   []int64
	triggered []int64
	deleted   []int64
}

func (f *fakeSched) AddTask(task *store.Task) error {
	f.added = append(f.added, task)
	return nil
}
func (f *fakeSched) PauseTask(_ context.Context, id int64) error {
	f.paused = append(f.paused, id)
	return nil
}
func (f *fakeSched) ResumeTask(_ context.Context, id int64) error {
	f.resumed = append(f.resumed, id)
	return nil
}
func (f *fakeSched) DeleteTask(_ context.Context, id int64) error {
	f.deleted = append(f.deleted, id)
	return nil
}
func (f *fakeSched) TriggerNow(_ context.Context, id int64) error {
	f.triggered = append(f.triggered, id)
	return nil
}

func newTestBot(t *testing.T) (*Bot, *fakeTGAPI, *fakeSched, *store.Store) {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	api := &fakeTGAPI{}
	sched := &fakeSched{}
	ociMgr := &fakeOCIMgr{
		profiles: []string{"sg"},
		ads:      []string{"AD-1", "AD-2"},
		subs:     []oci.SubnetInfo{{ID: "ocid1.subnet.oc1..sub1", DisplayName: "pub-sub", CIDRBlock: "10.0.0.0/24", Public: true}},
		imgs:     []oci.ImageInfo{{ID: "ocid1.image.oc1..img1", DisplayName: "Canonical-Ubuntu-24.04-aarch64"}},
	}

	b := &Bot{
		api:       api,
		store:     st,
		scheduler: sched,
		oci:       ociMgr,
		loc:       time.UTC,
		sessions:  make(map[int64]*wizardSession),
	}
	return b, api, sched, st
}

func sendTestText(ctx context.Context, b *Bot, uid, chatID int64, text string) {
	b.handleMessage(ctx, nil, &models.Update{
		Message: &models.Message{
			ID:   1,
			From: &models.User{ID: uid},
			Chat: models.Chat{ID: chatID},
			Text: text,
		},
	})
}

func TestAuthMiddleware(t *testing.T) {
	allowed := map[int64]struct{}{1001: {}}
	called := 0
	mw := authMiddleware(allowed, nil)(func(_ context.Context, _ *tgbot.Bot, _ *models.Update) {
		called++
	})

	// Unauthorized user must be dropped
	mw(context.Background(), nil, &models.Update{
		Message: &models.Message{From: &models.User{ID: 9999}},
	})
	if called != 0 {
		t.Fatalf("expected unauthorized user to be blocked, called=%d", called)
	}

	// Authorized message passes
	mw(context.Background(), nil, &models.Update{
		Message: &models.Message{From: &models.User{ID: 1001}},
	})
	if called != 1 {
		t.Fatalf("expected authorized user to pass, called=%d", called)
	}
}

func TestParseIntervalAndOptionalTime(t *testing.T) {
	cases := []struct {
		in   string
		want int
		err  bool
	}{
		{"1", 60, false},
		{"5", 300, false},
		{"45s", 45, false},
		{"2m", 120, false},
		{"1m30s", 90, false},
		{"0", 0, true},
		{"-5s", 0, true},
		{"abc", 0, true},
	}
	for _, tc := range cases {
		got, err := ParseIntervalInput(tc.in)
		if (err != nil) != tc.err {
			t.Fatalf("ParseIntervalInput(%q) err=%v wantErr=%v", tc.in, err, tc.err)
		}
		if err == nil && got != tc.want {
			t.Fatalf("ParseIntervalInput(%q)=%d want=%d", tc.in, got, tc.want)
		}
	}

	jitterCases := []struct {
		in   string
		want int
		err  bool
	}{
		{"0", 0, false},
		{"none", 0, false},
		{"1", 60, false},
		{"2", 120, false},
		{"30s", 30, false},
		{"-1", 0, true},
		{"-10s", 0, true},
		{"bad", 0, true},
	}
	for _, tc := range jitterCases {
		got, err := ParseJitterInput(tc.in)
		if (err != nil) != tc.err {
			t.Fatalf("ParseJitterInput(%q) err=%v wantErr=%v", tc.in, err, tc.err)
		}
		if err == nil && got != tc.want {
			t.Fatalf("ParseJitterInput(%q)=%d want=%d", tc.in, got, tc.want)
		}
	}

	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	if parsed, err := ParseOptionalTime("none", now, time.UTC); err != nil || parsed != nil {
		t.Fatalf("expected nil for none, got %v, %v", parsed, err)
	}
	if parsed, err := ParseOptionalTime("+2h", now, time.UTC); err != nil || parsed == nil || !parsed.Equal(now.Add(2*time.Hour)) {
		t.Fatalf("unexpected +2h parse: %v, %v", parsed, err)
	}
	if parsed, err := ParseOptionalTime("+3d", now, time.UTC); err != nil || parsed == nil || !parsed.Equal(now.Add(72*time.Hour)) {
		t.Fatalf("unexpected +3d parse: %v, %v", parsed, err)
	}
	if parsed, err := ParseOptionalTime("2026-12-03 08:30", now, time.UTC); err != nil || parsed == nil || parsed.Hour() != 8 || parsed.Minute() != 30 {
		t.Fatalf("unexpected clock parse: %v, %v", parsed, err)
	}
}

func TestFormatSuccessMessage(t *testing.T) {
	task := &store.Task{
		ID:           7,
		Name:         "sg-arm-<prod>",
		AttemptCount: 42,
		InstanceSpec: store.InstanceSpec{
			Profile:          "sg",
			Shape:            "VM.Standard.A1.Flex",
			OCPUs:            4,
			MemoryInGBs:      24,
			BootVolumeSizeGB: 50,
		},
	}
	res := &oci.LaunchResult{
		InstanceID:         "ocid1.instance.oc1..abc",
		AvailabilityDomain: "Uocm:AP-SINGAPORE-1-AD-1",
		PublicIP:           "129.150.10.20",
		PrivateIP:          "10.0.0.15",
		IPv6:               "2603:c020:1::99",
	}

	msg := FormatSuccessMessage(task, res, time.UTC)
	for _, substr := range []string{
		"OCI 实例开机成功",
		"sg-arm-&lt;prod&gt;",
		"4 OCPU / 24 GB / 50 GB Boot",
		"ocid1.instance.oc1..abc",
		"129.150.10.20",
		"2603:c020:1::99",
		"10.0.0.15",
		"42",
	} {
		if !strings.Contains(msg, substr) {
			t.Fatalf("expected %q in formatted message:\n%s", substr, msg)
		}
	}
}

func TestWizardEndToEndFlow(t *testing.T) {
	ctx := context.Background()
	b, api, sched, _ := newTestBot(t)

	const uid int64 = 1001
	const chatID int64 = 1001

	for _, cmd := range []string{
		"/new",
		"/prof_1",
		"/shape_1",
		"/ad_all",
		"/sub_default",
		"/img_1",
		"/name_default",
		"/ssh_default",
		"/sched_interval",
		"/int_5m",
		"/adv_jitter",
		"2",
		"/adv_done",
		"/toggle_ipv6",
		"/confirm",
	} {
		sendTestText(ctx, b, uid, chatID, cmd)
	}

	api.assertNoReplyMarkup(t)

	if len(sched.added) != 1 {
		t.Fatalf("expected 1 task added to scheduler, got %d", len(sched.added))
	}
	task := sched.added[0]
	if task.InstanceSpec.Shape != "VM.Standard.A1.Flex" ||
		task.InstanceSpec.OCPUs != 4 ||
		len(task.InstanceSpec.AvailabilityDomains) != 2 ||
		task.InstanceSpec.SubnetOCID != "ocid1.subnet.oc1..def" ||
		!task.InstanceSpec.AssignIPv6 ||
		task.InstanceSpec.ImageOCID != "ocid1.image.oc1..img1" ||
		task.ScheduleSpec.IntervalSec != 300 ||
		task.ScheduleSpec.JitterSec != 120 {
		t.Fatalf("unexpected created task: %+v", task)
	}
}

func TestWizardStaleCommandAndBotMention(t *testing.T) {
	ctx := context.Background()
	b, api, _, _ := newTestBot(t)

	const uid int64 = 1001
	const chatID int64 = 1001

	// Wizard command with no active session
	sendTestText(ctx, b, uid, chatID, "/prof_1")
	if len(api.sent) == 0 || !strings.Contains(api.sent[len(api.sent)-1].Text, "/new") {
		t.Fatalf("expected expired/missing session prompt with /new, got: %#v", api.sent)
	}

	// Start wizard and trigger profile with @botusername suffix
	sendTestText(ctx, b, uid, chatID, "/new@autora_bot")
	sendTestText(ctx, b, uid, chatID, "/prof_1@autora_bot")

	sess, ok := b.getSession(uid)
	if !ok || sess.Step != stepShape {
		t.Fatalf("expected session in stepShape after /prof_1@autora_bot, got ok=%v sess=%+v", ok, sess)
	}

	// Re-click /prof_1 from earlier message -> must be ignored without corrupting stepShape
	sendTestText(ctx, b, uid, chatID, "/prof_1")
	sess, ok = b.getSession(uid)
	if !ok || sess.Step != stepShape {
		t.Fatalf("expected session to remain in stepShape, got ok=%v sess=%+v", ok, sess)
	}
	lastMsg := api.sent[len(api.sent)-1].Text
	if !strings.Contains(lastMsg, "其他步骤") {
		t.Fatalf("expected step mismatch notice, got: %s", lastMsg)
	}
	api.assertNoReplyMarkup(t)
}

func TestTaskAndProfileClickableCommands(t *testing.T) {
	ctx := context.Background()
	b, api, sched, st := newTestBot(t)

	const uid int64 = 1001
	const chatID int64 = 1001

	task, err := st.CreateTask(ctx, &store.Task{
		Name:      "arm-test",
		ChatID:    chatID,
		CreatedBy: uid,
		Status:    store.StatusActive,
		InstanceSpec: store.InstanceSpec{
			Profile:             "sg",
			CompartmentOCID:     "ocid1.tenancy.oc1..t",
			Shape:               "VM.Standard.A1.Flex",
			OCPUs:               4,
			MemoryInGBs:         24,
			BootVolumeSizeGB:    50,
			AvailabilityDomains: []string{"AD-1"},
			SubnetOCID:          "ocid1.subnet.oc1..def",
			ImageOCID:           "ocid1.image.oc1..img1",
		},
		ScheduleSpec: store.ScheduleSpec{
			Type:        store.ScheduleInterval,
			IntervalSec: 60,
		},
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}

	sendTestText(ctx, b, uid, chatID, "/profiles")
	sendTestText(ctx, b, uid, chatID, "/prof_test_1")
	sendTestText(ctx, b, uid, chatID, "/list")
	listText := api.sent[len(api.sent)-1].Text
	taskCmd := fmt.Sprintf("/task_%d", task.ID)
	if !strings.Contains(listText, taskCmd) || strings.Contains(listText, "<code>"+taskCmd+"</code>") {
		t.Fatalf("expected plain clickable %s in list text:\n%s", taskCmd, listText)
	}

	sendTestText(ctx, b, uid, chatID, fmt.Sprintf("/task_%d", task.ID))
	sendTestText(ctx, b, uid, chatID, fmt.Sprintf("/pause_%d", task.ID))
	sendTestText(ctx, b, uid, chatID, fmt.Sprintf("/resume_%d", task.ID))
	sendTestText(ctx, b, uid, chatID, fmt.Sprintf("/run_%d", task.ID))
	sendTestText(ctx, b, uid, chatID, fmt.Sprintf("/del_%d", task.ID))
	delPrompt := api.sent[len(api.sent)-1].Text
	if !strings.Contains(delPrompt, fmt.Sprintf("/del_confirm_%d", task.ID)) {
		t.Fatalf("expected /del_confirm_%d in delete confirmation prompt:\n%s", task.ID, delPrompt)
	}
	sendTestText(ctx, b, uid, chatID, fmt.Sprintf("/del_confirm_%d", task.ID))

	if len(sched.paused) != 1 || sched.paused[0] != task.ID {
		t.Fatalf("unexpected paused calls: %v", sched.paused)
	}
	if len(sched.resumed) != 1 || sched.resumed[0] != task.ID {
		t.Fatalf("unexpected resumed calls: %v", sched.resumed)
	}
	if len(sched.triggered) != 1 || sched.triggered[0] != task.ID {
		t.Fatalf("unexpected triggered calls: %v", sched.triggered)
	}
	if len(sched.deleted) != 1 || sched.deleted[0] != task.ID {
		t.Fatalf("unexpected deleted calls: %v", sched.deleted)
	}
	api.assertNoReplyMarkup(t)
}
