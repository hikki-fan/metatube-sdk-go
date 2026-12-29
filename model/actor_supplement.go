package model

import "time"

// ActorSupplement stores the last verified record and its independent retry deadline.
type ActorSupplement struct {
	Provider   string `gorm:"primaryKey"`
	ActorID    string `gorm:"primaryKey"`
	Source     string `gorm:"primaryKey"`
	RecordID   string `gorm:"primaryKey"`
	NativeName string
	Evidence   string
	Fields     ActorInfo `gorm:"serializer:json;type:text"`
	FetchedAt  time.Time
	ExpiresAt  time.Time
	RetryAt    time.Time
	Status     string
}

type ActorImage struct {
	Source  string `json:"source"`
	URL     string `json:"url"`
	Version string `json:"version,omitempty"`
	Width   int    `json:"width,omitempty"`
	Height  int    `json:"height,omitempty"`
}
