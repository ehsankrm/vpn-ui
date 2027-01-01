package service

import "github.com/mhsanaei/3x-ui/v2/database/model"

// Never mutate the shared cached snapshot while projecting it for a caller.
// Overview grants host visibility, including aggregate TCP/UDP counts.
// Representatives still see only their own quota, not global customer traffic.
// CanViewServerResources reports whether the user may see host CPU/RAM/Swap/Disk usage.
// Panel owners always can; resellers/sub-resellers/non-owner admins require explicit grant.
func CanViewServerResources(user *model.User) bool {
	return user != nil && user.Enable && (user.IsPanelOwner || user.AllowServerResources)
}

func StatusForUser(status *Status, user *model.User) *Status {
	if status == nil {
		return status
	}
	hideResources := !CanViewServerResources(user)
	isRep := user.IsRepresentativeAccount()
	if !isRep && !hideResources {
		return status
	}
	result := *status
	if isRep {
		result.NetTraffic.Sent, result.NetTraffic.Recv = 0, 0
		result.NetIO.Up, result.NetIO.Down = 0, 0
		result.NetIOByIface = []NetIOIface{}
		result.Xray.ErrorMsg = ""
	}
	if hideResources {
		result.Cpu = 0
		result.CpuCores = 0
		result.LogicalPro = 0
		result.CpuSpeedMhz = 0
		result.CpuSpeedCurMhz = 0
		result.CpuModel = ""
		result.MemHW = MemHardware{}
		result.Mem.Current, result.Mem.Total = 0, 0
		result.Swap.Current, result.Swap.Total = 0, 0
		result.Disk.Current, result.Disk.Total = 0, 0
	}
	return &result
}
