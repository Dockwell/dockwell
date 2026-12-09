// SPDX-License-Identifier: AGPL-3.0-only

package apicli

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/alertoutcome"
)

func deliveryChinese(getenv func(string) string) bool {
	if getenv == nil {
		return false
	}
	for _, key := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		if locale := getenv(key); locale != "" {
			locale, _, _ = strings.Cut(locale, ".")
			locale, _, _ = strings.Cut(locale, "@")
			locale = strings.ReplaceAll(locale, "_", "-")
			return strings.EqualFold(locale, "zh-CN") || strings.EqualFold(locale, "zh-Hans") || strings.EqualFold(locale, "zh")
		}
	}
	return false
}

func deliveryWord(zh bool, en, cn string) string {
	if zh {
		return cn
	}
	return en
}

func outcomeForDelivery(d *dockwellv1.AlertDelivery) *alertoutcome.Outcome {
	o := d.GetOutcome()
	if o.GetCode() == 0 {
		o = alertoutcome.Legacy(d.GetSaid(), d.GetOk())
		if o == nil && d.GetAlertId() != "" {
			o = &alertoutcome.Outcome{Code: alertoutcome.Pending}
		}
	}
	return o
}

func alertDeliveryText(d *dockwellv1.AlertDelivery, now time.Time, zh bool) string {
	o := outcomeForDelivery(d)
	if o == nil {
		return ""
	}
	words := deliverySentence(o, now, zh)
	reply, recorded := o.GetReceiverDetail(), o.GetRecordedDetail()
	space := deliveryWord(zh, " ", "")
	if last := o.GetLastAttempt(); last != nil && (o.GetCode() == alertoutcome.GaveUp || o.GetCode() == alertoutcome.Pending) {
		if sentence := deliverySentence(last, now, zh); sentence != "" {
			words += space + sentence
		}
		reply, recorded = last.GetReceiverDetail(), last.GetRecordedDetail()
	}
	if words == "" && reply == "" && recorded == "" {
		recorded = d.GetSaid()
	}
	if reply != "" {
		words = addDeliveryDetail(words, deliveryWord(zh, "The receiver said ", "接收方回复："), reply, space)
	}
	if recorded != "" {
		words = addDeliveryDetail(words, deliveryWord(zh, "Recorded as ", "原记录："), recorded, space)
	}
	return words
}

func addDeliveryDetail(words, label, detail, separator string) string {
	if words != "" {
		words += separator
	}
	return words + label + strconv.Quote(detail)
}

func deliveryErrorText(err error, zh bool) string {
	var refused *connect.Error
	if !errors.As(err, &refused) {
		return ""
	}
	for _, detail := range refused.Details() {
		value, err := detail.Value()
		if err != nil {
			continue
		}
		if outcome, ok := value.(*dockwellv1.AlertDeliveryOutcome); ok {
			return deliveryWord(zh, "Dockwell didn't send the test. ", "Dockwell 未发送测试消息。") + deliverySentence(outcome, time.Time{}, zh)
		}
	}
	return ""
}

func deliveryReason(reason alertoutcome.Reason, zh bool) string {
	switch reason {
	case dockwellv1.AlertDeliveryOutcome_REASON_CONNECTION_NOT_MAIL:
		return deliveryWord(zh, "This connection isn't a mail server. Pick an SMTP connection for this channel.", "此连接不是邮件服务器。请为此渠道选择 SMTP 连接。")
	case dockwellv1.AlertDeliveryOutcome_REASON_MAIL_TRANSPORT:
		return deliveryWord(zh, "The connection can't send alert email with these settings. Check the mail server address. Enable TLS or STARTTLS if the connection signs in or sends outside this private network.", "此连接的设置无法用于发送告警邮件。请检查邮件服务器地址。需要登录或使用专用网络之外的服务器时，请启用 TLS 或 STARTTLS。")
	case dockwellv1.AlertDeliveryOutcome_REASON_CONNECTION_SHARED:
		return deliveryWord(zh, "Sharing is turned on for this mail connection. Add a dedicated mail connection for alerts or turn off sharing on this one.", "此邮件连接已开启共享。请添加专用于告警的邮件连接，或关闭此连接的共享。")
	case dockwellv1.AlertDeliveryOutcome_REASON_CONNECTION_USED_BY_APP:
		return deliveryWord(zh, "An app uses this mail connection. Add a separate mail connection for alerts.", "有应用正在使用此邮件连接。请为告警另建一个邮件连接。")
	case dockwellv1.AlertDeliveryOutcome_REASON_APP_HOLDS_PASSWORD:
		return deliveryWord(zh, "An app holds the password for this mail connection. Save a password made for alerts alone and revoke the app's old password at your mail provider.", "有应用持有此邮件连接的密码。请保存告警专用密码，并在邮件服务提供商处撤销应用原先使用的密码。")
	case dockwellv1.AlertDeliveryOutcome_REASON_CONNECTION_UNREADABLE:
		return deliveryWord(zh, "Dockwell couldn't read the mail connection. Open it and check that its settings are available.", "Dockwell 无法读取邮件连接。请打开连接并确认可以读取其设置。")
	case dockwellv1.AlertDeliveryOutcome_REASON_CHANNEL_UNREADABLE:
		return deliveryWord(zh, "Dockwell couldn't read the alert channel. Open it and check that its settings are available.", "Dockwell 无法读取告警渠道。请打开渠道并确认可以读取其设置。")
	case dockwellv1.AlertDeliveryOutcome_REASON_ADDRESS_METADATA:
		return deliveryWord(zh, "The address belongs to a cloud metadata service. Use the receiver's domain or address.", "该地址属于云元数据服务。请使用接收方的域名或地址。")
	case dockwellv1.AlertDeliveryOutcome_REASON_ADDRESS_LINK_LOCAL:
		return deliveryWord(zh, "The receiver's address is link-local. Use a domain or an address this server can route to.", "接收方使用链路本地地址。请使用此服务器可访问的域名或地址。")
	case dockwellv1.AlertDeliveryOutcome_REASON_ADDRESS_MULTICAST:
		return deliveryWord(zh, "The receiver's address is multicast. Use the domain or address of a single receiver.", "接收方使用组播地址。请使用单个接收方的域名或地址。")
	case dockwellv1.AlertDeliveryOutcome_REASON_ADDRESS_UNSPECIFIED:
		return deliveryWord(zh, "The receiver's address is unspecified. Enter its domain or address.", "未指定接收方地址。请输入接收方的域名或地址。")
	case dockwellv1.AlertDeliveryOutcome_REASON_ADDRESS_BROADCAST:
		return deliveryWord(zh, "The receiver's address is a broadcast address. Use the domain or address of a single receiver.", "接收方使用广播地址。请使用单个接收方的域名或地址。")
	case dockwellv1.AlertDeliveryOutcome_REASON_ADDRESS_RESERVED:
		return deliveryWord(zh, "The receiver's address is reserved. Use its domain or the server's public or private address.", "接收方使用保留地址。请使用其域名或服务器的公网或专用地址。")
	case dockwellv1.AlertDeliveryOutcome_REASON_ADDRESS_THIS_SERVER:
		return deliveryWord(zh, "The receiver's address belongs to this server. Use an address on another server.", "接收方地址属于此服务器。请使用其他服务器上的地址。")
	case dockwellv1.AlertDeliveryOutcome_REASON_ADDRESS_PRIVATE:
		return deliveryWord(zh, "The receiver is on a private network this channel can't use. Use a reachable address.", "接收方位于此渠道无法使用的专用网络。请使用可访问的地址。")
	case dockwellv1.AlertDeliveryOutcome_REASON_ADDRESS_REQUIRES_TLS:
		return deliveryWord(zh, "The receiver is on the internet. Use TLS to send to it.", "接收方位于互联网上。请使用 TLS 发送。")
	case dockwellv1.AlertDeliveryOutcome_REASON_ADDRESS_FLEET_NETWORK:
		return deliveryWord(zh, "The receiver is on the fleet's private network. Use its domain or an address on this server's own network.", "接收方位于服务器组的专用网络。请使用其域名或此服务器所在网络的地址。")
	case alertoutcome.WaitRateLimit:
		return deliveryWord(zh, "Dockwell will send when the receiver's rate limit clears.", "接收方解除限流后，Dockwell 将发送消息。")
	case alertoutcome.WaitChannelBusy:
		return deliveryWord(zh, "Dockwell is sending through this channel. It sends one message at a time.", "Dockwell 正在通过此渠道发送消息。每次只发送一条。")
	default:
		return ""
	}
}

func deliverySentence(o *alertoutcome.Outcome, now time.Time, zh bool) string {
	if words := deliveryReason(o.GetReason(), zh); words != "" {
		return words
	}
	status := ""
	if n := o.GetStatus(); n != 0 {
		status = fmt.Sprintf(" (%d)", n)
		if zh {
			status = fmt.Sprintf("（%d）", n)
		}
	}
	switch o.GetCode() {
	case alertoutcome.Sent:
		return deliveryWord(zh, "The receiver accepted the message"+status+".", "接收方已接受消息"+status+"。")
	case alertoutcome.Pending:
		if o.GetLastAttempt() != nil {
			if next := o.GetRetryAt(); next != nil && next.AsTime().After(now) {
				at := next.AsTime().Local().Format("2006-01-02 15:04 MST")
				return deliveryWord(zh, "Dockwell will try again at "+at+".", "Dockwell 将于 "+at+" 重试。")
			}
			return deliveryWord(zh, "Dockwell will try again.", "Dockwell 将重试。")
		}
		return deliveryWord(zh, "The message is waiting to be sent.", "消息正在等待发送。")
	case alertoutcome.ResolvedBeforeSend:
		return deliveryWord(zh, "The alert resolved before this message could go out.", "告警已在消息发出前解除。")
	case alertoutcome.ChannelRemoved:
		return deliveryWord(zh, "The channel was removed before this message could go out.", "渠道已在消息发出前移除。")
	case alertoutcome.Unreachable:
		return deliveryWord(zh, "Dockwell couldn't reach the receiver. Check its address and whether it's online.", "Dockwell 无法连接接收方。请检查地址并确认接收方在线。")
	case alertoutcome.ReceiverRefused:
		return deliveryWord(zh, "The receiver refused the message"+status+". Check the receiver's settings.", "接收方拒绝了消息"+status+"。请检查接收方的设置。")
	case alertoutcome.SignInRefused:
		if name := o.GetConnection(); name != "" {
			return deliveryWord(zh, "The mail server refused sign-in for "+name+status+". Check its user and password.", "邮件服务器拒绝了连接 "+name+" 的登录"+status+"。请检查该连接的用户名和密码。")
		}
		return deliveryWord(zh, "The mail server refused sign-in"+status+". Check the channel's user and password.", "邮件服务器拒绝登录"+status+"。请检查渠道的用户名和密码。")
	case alertoutcome.TimedOut:
		return deliveryWord(zh, "The receiver didn't answer in time. Check whether it's online.", "接收方未及时响应。请确认接收方在线。")
	case alertoutcome.GaveUp:
		switch n := o.GetAttempts(); n {
		case 0:
			return deliveryWord(zh, "Dockwell stopped trying to send this message.", "Dockwell 已停止尝试发送此消息。")
		case 1:
			return deliveryWord(zh, "Dockwell stopped trying after 1 attempt.", "Dockwell 尝试 1 次后停止发送。")
		default:
			return deliveryWord(zh, fmt.Sprintf("Dockwell stopped trying after %d attempts.", n), fmt.Sprintf("Dockwell 尝试 %d 次后停止发送。", n))
		}
	case alertoutcome.RateLimited:
		return deliveryWord(zh, "The receiver rate limited this delivery"+status+".", "接收方对此消息限流"+status+"。")
	case alertoutcome.AddressBlocked:
		return deliveryWord(zh, "Dockwell blocked the receiver's address. Check where the channel sends.", "Dockwell 已阻止向该接收方地址发送消息。请检查渠道的发送目标。")
	case alertoutcome.TLSCertificateInvalid:
		return deliveryWord(zh, "The receiver's TLS certificate couldn't be verified. Check its certificate and server name.", "无法验证接收方的 TLS 证书。请检查证书和服务器名称。")
	case alertoutcome.StartTLSUnavailable:
		return deliveryWord(zh, "The mail server didn't offer STARTTLS. Use TLS or a server that offers STARTTLS.", "邮件服务器未提供 STARTTLS。请使用 TLS 或改用提供 STARTTLS 的服务器。")
	case alertoutcome.SignInRequiresTLS:
		return deliveryWord(zh, "Dockwell sends a password only over TLS, so it sent nothing. Turn on TLS or STARTTLS.", "Dockwell 仅通过 TLS 发送密码，因此未发送消息。请启用 TLS 或 STARTTLS。")
	case alertoutcome.SignInUnavailable:
		if name := o.GetConnection(); name != "" {
			return deliveryWord(zh, "The mail server didn't offer sign-in. Pick a mail connection other than "+name+" that supports it.", "邮件服务器未提供登录功能。请选择 "+name+" 之外支持登录的邮件连接。")
		}
		return deliveryWord(zh, "The mail server didn't offer sign-in. Clear the channel's user or use a server that takes one.", "邮件服务器未提供登录功能。请清空渠道的用户名，或改用支持登录的服务器。")
	case alertoutcome.SignInMethodUnsupported:
		return deliveryWord(zh, "The mail server didn't offer a supported sign-in method. Use a server that offers PLAIN or LOGIN.", "邮件服务器未提供受支持的登录方式。请改用提供 PLAIN 或 LOGIN 的服务器。")
	case alertoutcome.InvalidSender:
		return deliveryWord(zh, "The sender address is invalid. Enter a valid email address.", "发件人地址无效。请输入有效的电子邮件地址。")
	case alertoutcome.RecipientsRefused:
		return deliveryWord(zh, "The mail server refused every recipient. Check their addresses.", "邮件服务器拒绝了所有收件人。请检查收件人地址。")
	case alertoutcome.SomeRecipientsRefused:
		return deliveryWord(zh, "The mail server accepted the message for some recipients. Check the refused addresses.", "邮件服务器仅接受了发给部分收件人的消息。请检查被拒绝的地址。")
	case alertoutcome.ConnectionMissing:
		return deliveryWord(zh, "The channel's mail connection is missing. Pick a mail connection for this channel.", "找不到此渠道的邮件连接。请为渠道选择邮件连接。")
	case alertoutcome.ConnectionUnusable:
		return deliveryWord(zh, "Dockwell couldn't use the channel's mail connection. Check its settings.", "Dockwell 无法使用此渠道的邮件连接。请检查连接设置。")
	case alertoutcome.InvalidURL:
		return deliveryWord(zh, "The channel's URL is invalid. Check the URL it sends to.", "渠道的网址无效。请检查发送目标的网址。")
	case alertoutcome.UnsupportedChannel:
		return deliveryWord(zh, "Dockwell couldn't send through this type of channel. Choose a supported channel.", "Dockwell 无法通过此类渠道发送消息。请选择受支持的渠道。")
	case alertoutcome.MessageUnwritable:
		return deliveryWord(zh, "Dockwell couldn't prepare the message, so it didn't send.", "Dockwell 无法准备消息，因此未能发送。")
	case alertoutcome.Undelivered:
		return deliveryWord(zh, "The message didn't go out.", "消息未发出。")
	case alertoutcome.ReplyTooLarge:
		return deliveryWord(zh, "The receiver's reply was too large for Dockwell to read.", "接收方的回复太大，Dockwell 无法读取。")
	default:
		return ""
	}
}

func deliveryAbout(about string, zh bool) string {
	if zh {
		if title, found := strings.CutPrefix(about, "Resolved: "); found {
			return "已解除：" + title
		}
		if about == "Test message" {
			return "测试消息"
		}
	}
	return about
}

func deliveryTable(w io.Writer, deliveries []*dockwellv1.AlertDelivery, now time.Time, zh bool) {
	if len(deliveries) == 0 {
		fmt.Fprintln(w, deliveryWord(zh, "No deliveries.", "暂无投递记录。"))
		return
	}
	tw := newTable(w)
	row(tw, deliveryWord(zh, "Time", "时间"), deliveryWord(zh, "Channel", "渠道"),
		deliveryWord(zh, "About", "消息"), deliveryWord(zh, "Outcome", "投递结果"))
	for _, d := range deliveries {
		row(tw, orDash(when(d.GetTime(), now)), orDash(d.GetChannel()), orDash(deliveryAbout(d.GetAbout(), zh)), orDash(alertDeliveryText(d, now, zh)))
	}
	_ = tw.Flush()
}

func alertChannelTable(w io.Writer, channels []*dockwellv1.AlertChannelInfo, now time.Time, zh bool) {
	if len(channels) == 0 {
		fmt.Fprintln(w, deliveryWord(zh, "No channels.", "暂无渠道。"))
		return
	}
	tw := newTable(w)
	row(tw, "ID", deliveryWord(zh, "Name", "名称"), deliveryWord(zh, "Type", "类型"),
		deliveryWord(zh, "Target", "目标"), deliveryWord(zh, "Rules", "规则数"), deliveryWord(zh, "Last outcome", "最近投递结果"))
	for _, c := range channels {
		last := c.GetLast()
		words := alertDeliveryText(last, now, zh)
		if last.GetOk() && last.GetAbout() != "" && outcomeForDelivery(last).GetCode() != alertoutcome.SomeRecipientsRefused {
			words = deliveryAbout(last.GetAbout(), zh)
		}
		row(tw, c.GetId(), c.GetName(), c.GetType(), orDash(c.GetTarget()), strconv.Itoa(int(c.GetRules())), orDash(words))
	}
	_ = tw.Flush()
}
