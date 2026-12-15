package model

// FairUsePolicy limits the rate after the active traffic cycle reaches ThresholdBytes.
// It is used only by accounts with an unlimited traffic quota.
type FairUsePolicy struct {
	ThresholdBytes int64   `json:"thresholdBytes"`
	DownKBps       float64 `json:"downKBps"`
	UpKBps         float64 `json:"upKBps"`
	DownUnit       string  `json:"downUnit,omitempty"`
	UpUnit         string  `json:"upUnit,omitempty"`
	ShowOnSub      bool    `json:"showOnSub"`
}
