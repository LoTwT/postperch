package domain

import "fmt"

const (
	SettingKeyRetentionSettings      = "retention_settings"
	SettingKeyEventsPrunedThroughSeq = "events_pruned_through_seq"

	DefaultEventRetentionDays         = 30
	MinEventRetentionDays             = 7
	MaxEventRetentionDays             = 365
	DefaultEventMinKeepCount          = 5000
	MinEventMinKeepCount              = 500
	MaxEventMinKeepCount              = 100000
	DefaultEntityArchiveRetentionDays = 90
	MinEntityArchiveRetentionDays     = 7
	MaxEntityArchiveRetentionDays     = 3650
)

// RetentionSettings configures controlled pruning of historical events and expired archived/dismissed entities.
type RetentionSettings struct {
	EventRetentionDays            int  `json:"event_retention_days"`
	EventMinKeepCount             int  `json:"event_min_keep_count"`
	EntityArchiveRetentionEnabled bool `json:"entity_archive_retention_enabled"`
	EntityArchiveRetentionDays    int  `json:"entity_archive_retention_days"`
}

// DefaultRetentionSettings returns the safe default desktop retention policy:
// events retained for 30 days (keeping at least 5,000 actual records), entity pruning opt-in (off by default).
func DefaultRetentionSettings() RetentionSettings {
	return RetentionSettings{
		EventRetentionDays:            DefaultEventRetentionDays,
		EventMinKeepCount:             DefaultEventMinKeepCount,
		EntityArchiveRetentionEnabled: false,
		EntityArchiveRetentionDays:    DefaultEntityArchiveRetentionDays,
	}
}

// ValidateRetentionSettings strictly validates bounds for all retention configuration fields.
func ValidateRetentionSettings(in RetentionSettings) (RetentionSettings, error) {
	if in.EventRetentionDays < MinEventRetentionDays || in.EventRetentionDays > MaxEventRetentionDays {
		return RetentionSettings{}, InvalidArgument(
			fmt.Sprintf(
				"event_retention_days must be between %d and %d",
				MinEventRetentionDays,
				MaxEventRetentionDays,
			),
		)
	}
	if in.EventMinKeepCount < MinEventMinKeepCount || in.EventMinKeepCount > MaxEventMinKeepCount {
		return RetentionSettings{}, InvalidArgument(
			fmt.Sprintf(
				"event_min_keep_count must be between %d and %d",
				MinEventMinKeepCount,
				MaxEventMinKeepCount,
			),
		)
	}
	if in.EntityArchiveRetentionDays < MinEntityArchiveRetentionDays || in.EntityArchiveRetentionDays > MaxEntityArchiveRetentionDays {
		return RetentionSettings{}, InvalidArgument(
			fmt.Sprintf(
				"entity_archive_retention_days must be between %d and %d",
				MinEntityArchiveRetentionDays,
				MaxEntityArchiveRetentionDays,
			),
		)
	}
	return in, nil
}

// RetentionRunSummary reports the actual record counts removed during a retention cycle.
type RetentionRunSummary struct {
	EventsDeleted          int64 `json:"events_deleted"`
	EntitiesDeleted        int64 `json:"entities_deleted"`
	MessagesDeleted        int64 `json:"messages_deleted"`
	DeliveriesDeleted      int64 `json:"deliveries_deleted"`
	EventsPrunedThroughSeq int64 `json:"events_pruned_through_seq"`
	BatchesExecuted        int   `json:"batches_executed"`
	ReachedBatchCap        bool  `json:"reached_batch_cap"`
}
