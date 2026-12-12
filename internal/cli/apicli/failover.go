// SPDX-License-Identifier: AGPL-3.0-only

package apicli

import (
	"fmt"
	"strconv"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
)

func failoverLossText(bound *int64, zh bool) string {
	if bound == nil {
		return deliveryWord(zh, "Recent writes may have been lost. Dockwell could not bound the loss window.", "最近的写入可能已丢失。Dockwell 无法确定丢失的时间范围。")
	}
	return fmt.Sprintf(deliveryWord(zh, "Up to %d s of recent writes may have been lost.", "最近最多 %d 秒的写入可能已丢失。"), *bound)
}

func failoverPlanNote(n *dockwellv1.PlanNote, zh bool) (string, bool) {
	names := n.GetNames()
	switch n.GetReason() {
	case "automatic_failover_data_loss":
		if len(names) >= 5 && names[4] == "sync" {
			if zh {
				return fmt.Sprintf("同步复制未丢失已提交的写入。自动故障转移已关闭，请将 %s 重建为副本。", names[0]), true
			}
			return n.GetMessage(), true
		}
		var bound *int64
		if len(names) >= 6 {
			if v, err := strconv.ParseInt(names[5], 10, 64); err == nil && v >= 0 {
				bound = &v
			}
		}
		follow := deliveryWord(zh, "Automatic failover is off until you rebuild a standby.", "自动故障转移已关闭，请重建备用副本。")
		if len(names) > 0 {
			follow = fmt.Sprintf(deliveryWord(zh, "Automatic failover is off until you rebuild %s as a replica.", "自动故障转移已关闭，请将 %s 重建为副本。"), names[0])
		}
		return failoverLossText(bound, zh) + deliveryWord(zh, " ", "") + follow, true
	case "database_failover_sync":
		return deliveryWord(zh, "No committed writes are lost once the standby confirms synchronous replication, but every write waits on it and stalls if it goes down.", "备库确认同步复制后，已提交的写入不会丢失。每次写入都要等待备库，备库中断时写入会暂停。"), true
	case "database_failover_async":
		if len(names) >= 2 {
			return fmt.Sprintf(deliveryWord(zh, "Automatic failover uses a %s s limit on sampled replication lag. Committed writes can also be lost between samples and until the old primary's %s s lease expires.", "自动故障转移的复制延迟采样上限为 %s 秒。采样间隔内和旧主库的 %s 秒租约到期前，已提交的写入也可能丢失。"), names[0], names[1]), true
		}
		return deliveryWord(zh, "Writes can be lost between samples and until the old primary's lease expires.", "采样间隔内和旧主库的租约到期前，写入可能丢失。"), true
	case "database_failover_cache_async":
		if len(names) > 0 {
			return fmt.Sprintf(deliveryWord(zh, "The backlog limit applies to the last sample. Writes can be lost until the old primary's %s s lease expires.", "复制积压上限适用于上一次采样。旧主库的 %s 秒租约到期前，写入可能丢失。"), names[0]), true
		}
		return deliveryWord(zh, "Writes can be lost until the old primary's lease expires.", "旧主库的租约到期前，写入可能丢失。"), true
	}
	return n.GetMessage(), false
}

func failoverIncidentDetail(alert *dockwellv1.Alert, zh bool) string {
	switch alert.GetVariant() {
	case "failover_completed", "failover_completed_cache":
		if !zh && alert.LossBoundSeconds != nil {
			return alert.GetDetail()
		}
		detail := failoverLossText(alert.LossBoundSeconds, zh)
		if alert.GetFailoverChangeUnfinished() {
			return detail + deliveryWord(zh, " Automatic failover is off. Open the change to check the remaining steps.", "自动故障转移已关闭。请打开变更以检查剩余步骤。")
		}
		return detail + deliveryWord(zh, " Automatic failover is off until you rebuild a standby.", "自动故障转移已关闭，请重建备用副本。")
	default:
		return alert.GetDetail()
	}
}
