package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// DefaultKeepFailed is the number of failed backups a schedule keeps when
// spec.retention.keepFailed is unset.
const DefaultKeepFailed = 3

// ConcurrencyPolicy says what a schedule does when its previous backup
// still runs at the next scheduled time.
// +kubebuilder:validation:Enum=Forbid;Allow
type ConcurrencyPolicy string

const (
	// ConcurrencyForbid skips the run while a backup of the schedule is in progress.
	ConcurrencyForbid ConcurrencyPolicy = "Forbid"
	// ConcurrencyAllow starts the run regardless.
	ConcurrencyAllow ConcurrencyPolicy = "Allow"
)

// BackupTemplate is the Backup a schedule creates at every run.
type BackupTemplate struct {
	// Labels added to every Backup of the schedule.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`

	// Annotations added to every Backup of the schedule.
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`

	// Spec of the Backups.
	Spec BackupSpec `json:"spec"`
}

// RetentionPolicy says which backups of a schedule are kept. A backup that
// completed is kept when any of keepLast, keepDaily, keepWeekly and
// keepMonthly keeps it; when none of them is set, every completed backup is
// kept. Failed and partially failed backups never count for these rules, so
// a failed run cannot push out a good backup; the newest keepFailed of them
// are kept. Everything else is deleted. Days, weeks and months are taken in
// the schedule's time zone.
type RetentionPolicy struct {
	// KeepLast keeps the newest N completed backups.
	// +optional
	// +kubebuilder:validation:Minimum=1
	KeepLast *int32 `json:"keepLast,omitempty"`

	// KeepDaily keeps the newest backup of each of the last N days that have one.
	// +optional
	// +kubebuilder:validation:Minimum=1
	KeepDaily *int32 `json:"keepDaily,omitempty"`

	// KeepWeekly keeps the newest backup of each of the last N ISO weeks that have one.
	// +optional
	// +kubebuilder:validation:Minimum=1
	KeepWeekly *int32 `json:"keepWeekly,omitempty"`

	// KeepMonthly keeps the newest backup of each of the last N months that have one.
	// +optional
	// +kubebuilder:validation:Minimum=1
	KeepMonthly *int32 `json:"keepMonthly,omitempty"`

	// KeepFailed keeps the newest N failed or partially failed backups for
	// inspection. Defaults to 3.
	// +optional
	// +kubebuilder:validation:Minimum=0
	KeepFailed *int32 `json:"keepFailed,omitempty"`
}

// BackupScheduleSpec describes a recurring backup.
type BackupScheduleSpec struct {
	// Schedule in cron format with five fields (minute, hour, day of month,
	// month, day of week), or a descriptor such as "@daily" or "@every 6h".
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	Schedule string `json:"schedule"`

	// TimeZone is the IANA time zone the schedule is read in, for example
	// "Europe/Istanbul". Defaults to UTC.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	TimeZone string `json:"timeZone,omitempty"`

	// Suspend stops new runs; running backups continue.
	// +optional
	Suspend bool `json:"suspend,omitempty"`

	// ConcurrencyPolicy says what happens when the previous backup of the
	// schedule still runs at the next scheduled time.
	// +optional
	// +kubebuilder:default=Forbid
	ConcurrencyPolicy ConcurrencyPolicy `json:"concurrencyPolicy,omitempty"`

	// StartingDeadlineSeconds is how late a run may start when its time was
	// missed (the operator was down or the schedule suspended). A missed
	// run older than this is skipped; unset means a missed run is always
	// started once.
	// +optional
	// +kubebuilder:validation:Minimum=1
	StartingDeadlineSeconds *int64 `json:"startingDeadlineSeconds,omitempty"`

	// Template of the Backup created at every run.
	Template BackupTemplate `json:"template"`

	// Retention says which backups of the schedule are kept. A Backup that
	// a kept Backup's incremental volume copy depends on is kept as well.
	// +optional
	Retention RetentionPolicy `json:"retention,omitempty"`

	// FullEvery bounds the chains of incremental volume copies of the
	// schedule's Backups (template spec.volumes.incremental.mode: Auto): a
	// volume is copied in full at least every fullEvery Backups that copy
	// it. It is written into every Backup as
	// spec.volumes.incremental.fullEvery. Defaults to 7.
	// +optional
	// +kubebuilder:default=7
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	FullEvery *int32 `json:"fullEvery,omitempty"`
}

// BackupScheduleStatus is the observed state of a BackupSchedule.
type BackupScheduleStatus struct {
	// ObservedGeneration is the generation the status was computed for.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// LastScheduleTime is the scheduled time of the newest run.
	// +optional
	LastScheduleTime *metav1.Time `json:"lastScheduleTime,omitempty"`

	// NextScheduleTime is the scheduled time of the next run.
	// +optional
	NextScheduleTime *metav1.Time `json:"nextScheduleTime,omitempty"`

	// LastBackup is the name of the newest Backup of the schedule.
	// +optional
	LastBackup string `json:"lastBackup,omitempty"`

	// LastBackupPhase is the phase of the newest Backup of the schedule.
	// +optional
	LastBackupPhase BackupPhase `json:"lastBackupPhase,omitempty"`

	// LastSuccessfulTime is the completion time of the newest Backup of the
	// schedule that completed without a failure.
	// +optional
	LastSuccessfulTime *metav1.Time `json:"lastSuccessfulTime,omitempty"`

	// Active lists the Backups of the schedule that are running.
	// +optional
	// +listType=set
	Active []string `json:"active,omitempty"`

	// Backups is the number of Backups of the schedule that exist.
	// +optional
	Backups int32 `json:"backups,omitempty"`

	// Conditions: Ready.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +patchStrategy=merge
	// +patchMergeKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

// BackupSchedule creates a Backup from its template at every scheduled time
// and deletes the Backups its retention no longer keeps.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 48",message="the name must have at most 48 characters"
// +kubebuilder:resource:scope=Cluster,shortName=kbs,categories=kbo
// +kubebuilder:printcolumn:name="Schedule",type=string,JSONPath=`.spec.schedule`
// +kubebuilder:printcolumn:name="Suspend",type=boolean,JSONPath=`.spec.suspend`
// +kubebuilder:printcolumn:name="Last backup",type=string,JSONPath=`.status.lastBackup`
// +kubebuilder:printcolumn:name="Last phase",type=string,JSONPath=`.status.lastBackupPhase`
// +kubebuilder:printcolumn:name="Last success",type=date,JSONPath=`.status.lastSuccessfulTime`
// +kubebuilder:printcolumn:name="Next",type=string,JSONPath=`.status.nextScheduleTime`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type BackupSchedule struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   BackupScheduleSpec   `json:"spec"`
	Status BackupScheduleStatus `json:"status,omitempty"`
}

// BackupScheduleList is a list of BackupSchedule objects.
// +kubebuilder:object:root=true
type BackupScheduleList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BackupSchedule `json:"items"`
}

// ConcurrencyOrDefault returns the configured policy, Forbid when unset.
func (s *BackupScheduleSpec) ConcurrencyOrDefault() ConcurrencyPolicy {
	if s.ConcurrencyPolicy == "" {
		return ConcurrencyForbid
	}
	return s.ConcurrencyPolicy
}

// FullEveryOrDefault returns the longest chain of volume copies,
// DefaultFullEvery when unset.
func (s *BackupScheduleSpec) FullEveryOrDefault() int {
	if s.FullEvery == nil || *s.FullEvery < 1 {
		return DefaultFullEvery
	}
	return int(*s.FullEvery)
}

// KeepFailedOrDefault returns the number of failed backups to keep.
func (r *RetentionPolicy) KeepFailedOrDefault() int {
	if r.KeepFailed == nil {
		return DefaultKeepFailed
	}
	return int(*r.KeepFailed)
}

// Prunes reports whether any keep rule is set, that is whether the
// schedule deletes restorable backups at all.
func (r *RetentionPolicy) Prunes() bool {
	return r.KeepLast != nil || r.KeepDaily != nil || r.KeepWeekly != nil || r.KeepMonthly != nil
}
