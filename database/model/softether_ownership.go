package model

// SoftEtherResourceOwnership is a durable marker proving that vpn-ui created a
// Hub, Listener, or Bridge. A matching external name/port is never auto-adopted.
type SoftEtherResourceOwnership struct {
	Id           int    `json:"id" gorm:"primaryKey;autoIncrement"`
	ResourceType string `json:"resourceType" gorm:"not null;uniqueIndex:ux_softether_resource,priority:1"`
	ResourceKey  string `json:"resourceKey" gorm:"not null;uniqueIndex:ux_softether_resource,priority:2"`
	CreatedAt    int64  `json:"createdAt" gorm:"not null;default:0"`
}

// SoftEtherResourceBinding records every inbound that intentionally shares a
// panel-owned resource. It prevents a single-inbound owner assumption.
type SoftEtherResourceBinding struct {
	Id         int   `json:"id" gorm:"primaryKey;autoIncrement"`
	ResourceID int   `json:"resourceId" gorm:"not null;uniqueIndex:ux_softether_resource_binding,priority:1;index"`
	InboundID  int   `json:"inboundId" gorm:"not null;uniqueIndex:ux_softether_resource_binding,priority:2;index"`
	CreatedAt  int64 `json:"createdAt" gorm:"not null;default:0"`
}
