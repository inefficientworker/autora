package store

import "time"

// TaskStatus represents the lifecycle state of a scheduled launch task.
type TaskStatus string

const (
	StatusActive    TaskStatus = "active"
	StatusPaused    TaskStatus = "paused"
	StatusSucceeded TaskStatus = "succeeded"
	StatusExpired   TaskStatus = "expired"
)

// ScheduleType identifies how a task triggers launches.
type ScheduleType string

const (
	ScheduleInterval ScheduleType = "interval"
	ScheduleCron     ScheduleType = "cron"
)

// InstanceSpec holds the OCI compute instance configuration to launch.
type InstanceSpec struct {
	Profile             string   `json:"profile"`
	CompartmentOCID     string   `json:"compartment_ocid"`
	DisplayName         string   `json:"display_name"`
	Shape               string   `json:"shape"`
	OCPUs               float32  `json:"ocpus"`
	MemoryInGBs         float32  `json:"memory_in_gbs"`
	BootVolumeSizeGB    int64    `json:"boot_volume_size_gb"`
	AvailabilityDomains []string `json:"availability_domains"`
	SubnetOCID          string   `json:"subnet_ocid"`
	ImageOCID           string   `json:"image_ocid"`
	AssignPublicIP      bool     `json:"assign_public_ip"`
	AssignIPv6          bool     `json:"assign_ipv6,omitempty"`
	SSHAuthorizedKeys   string   `json:"ssh_authorized_keys"`
}

// ScheduleSpec defines when and how often a task runs.
type ScheduleSpec struct {
	Type        ScheduleType `json:"type"`
	IntervalSec int          `json:"interval_sec,omitempty"`
	JitterSec   int          `json:"jitter_sec,omitempty"`
	CronExpr    string       `json:"cron_expr,omitempty"`
	StartAt     *time.Time   `json:"start_at,omitempty"`
	EndAt       *time.Time   `json:"end_at,omitempty"`
	MaxAttempts int          `json:"max_attempts,omitempty"`
}

// Task represents a persisted OCI instance launch job.
type Task struct {
	ID                 int64
	Name               string
	ChatID             int64
	CreatedBy          int64
	Status             TaskStatus
	InstanceSpec       InstanceSpec
	ScheduleSpec       ScheduleSpec
	AttemptCount       int
	NextADIndex        int
	LastAttemptAt      *time.Time
	LastError          string
	NextRunAt          *time.Time
	LaunchedInstanceID string
	LaunchedPublicIP   string
	LaunchedPrivateIP  string
	LaunchedIPv6       string
	LaunchedAD         string
	CreatedAt          time.Time
	UpdatedAt          time.Time
}
