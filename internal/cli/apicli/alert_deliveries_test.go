// SPDX-License-Identifier: AGPL-3.0-only

package apicli

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"google.golang.org/protobuf/proto"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/alertoutcome"
)

func TestDeliveryCommandsWordOutcomesAndQuoteReplies(t *testing.T) {
	d := &dockwellv1.AlertDelivery{
		Channel: "ops", Said: "old English",
		Outcome: &alertoutcome.Outcome{
			Code: alertoutcome.GaveUp, Attempts: 3,
			LastAttempt: &alertoutcome.Outcome{Code: alertoutcome.ReceiverRefused, Status: 403, ReceiverDetail: "Permission denied"},
		},
	}
	for _, tt := range []struct {
		locale map[string]string
		want   []string
	}{
		{map[string]string{"LANG": "en_US.UTF-8"}, []string{"after 3 attempts", "refused the message (403)", "The receiver said \"Permission denied\""}},
		{map[string]string{"LC_MESSAGES": "zh_CN.UTF-8", "LANG": "en_US.UTF-8"}, []string{"尝试 3 次后停止发送", "拒绝了消息（403）", "接收方回复：\"Permission denied\""}},
		{map[string]string{"LC_ALL": "C", "LANG": "zh_CN.UTF-8"}, []string{"after 3 attempts", "refused the message (403)"}},
	} {
		e := &Env{Getenv: func(key string) string { return tt.locale[key] }}
		var output bytes.Buffer
		e.Out = &output
		r := runner{env: e, opts: &options{}}
		for _, response := range []proto.Message{
			&dockwellv1.ListAlertDeliveriesResponse{Deliveries: []*dockwellv1.AlertDelivery{d}},
			&dockwellv1.TestAlertChannelResponse{Delivery: d},
			&dockwellv1.ListAlertChannelsResponse{Channels: []*dockwellv1.AlertChannelInfo{{Name: "ops", Last: d}}},
		} {
			output.Reset()
			if err := r.print(response, false); err != nil {
				t.Fatal(err)
			}
			for _, want := range tt.want {
				if !strings.Contains(output.String(), want) {
					t.Errorf("%T with %v prints %q, want %q", response, tt.locale, output.String(), want)
				}
			}
			if strings.Contains(output.String(), d.GetSaid()) {
				t.Errorf("%T printed the legacy line too: %q", response, output.String())
			}
		}
	}
}

func TestDeliveryCLIReadsAnOlderServer(t *testing.T) {
	for _, tt := range []struct{ said, want string }{
		{"it resolved before this went", "告警已在消息发出前解除。"},
		{"Unexpected reply", "消息未发出。原记录：\"Unexpected reply\""},
	} {
		if got := alertDeliveryText(&dockwellv1.AlertDelivery{Said: tt.said}, time.Time{}, true); got != tt.want {
			t.Errorf("%q displays as %q, want %q", tt.said, got, tt.want)
		}
	}
}

func TestDeliveryCLIWordsTheRetryAndItsReason(t *testing.T) {
	next := timestamppb.New(time.Date(2026, 12, 9, 11, 0, 0, 0, time.UTC))
	d := &dockwellv1.AlertDelivery{
		About: "Resolved: example.com", Outcome: &alertoutcome.Outcome{
			Code: alertoutcome.Pending, RetryAt: next,
			LastAttempt: &alertoutcome.Outcome{Code: alertoutcome.RateLimited, Status: 429},
		},
	}
	var out bytes.Buffer
	deliveryTable(&out, []*dockwellv1.AlertDelivery{d}, next.AsTime().Add(-time.Minute), true)
	if got := out.String(); !strings.Contains(got, "已解除：example.com") || !strings.Contains(got, "重试。接收方对此消息限流（429）") ||
		!strings.Contains(got, next.AsTime().Local().Format("2006-01-02 15:04 MST")) || strings.Contains(got, "Resolved:") {
		t.Errorf("pending result = %s", got)
	}
	if got := alertDeliveryText(d, next.AsTime(), false); !strings.HasPrefix(got, "Dockwell will try again. ") {
		t.Errorf("due retry = %q", got)
	}
	d.Outcome.Reason = alertoutcome.WaitRateLimit
	if got := alertDeliveryText(d, next.AsTime(), false); !strings.HasPrefix(got, "Dockwell will send when the receiver's rate limit clears. ") {
		t.Errorf("held retry = %q", got)
	}
	err := connect.NewError(connect.CodeInvalidArgument, nil)
	detail, detailErr := connect.NewErrorDetail(&alertoutcome.Outcome{Code: alertoutcome.ConnectionUnusable, Reason: alertoutcome.AppHoldsPassword})
	if detailErr != nil {
		t.Fatal(detailErr)
	}
	err.AddDetail(detail)
	if got := deliveryErrorText(err, false); !strings.HasPrefix(got, "Dockwell didn't send the test. ") || !strings.Contains(got, "revoke the app's old password at your mail provider") {
		t.Errorf("mail connection remedy = %q", got)
	}
}

func TestAlertChannelTableShowsWhatWasSent(t *testing.T) {
	var out bytes.Buffer
	alertChannelTable(&out, []*dockwellv1.AlertChannelInfo{{
		Name: "ops", Last: &dockwellv1.AlertDelivery{
			Ok: true, About: "Test message", Outcome: &alertoutcome.Outcome{Code: alertoutcome.Sent, Status: 200},
		},
	}}, time.Time{}, true)
	if got := out.String(); !strings.Contains(got, "测试消息") || strings.Contains(got, "200") {
		t.Errorf("last delivery = %s", got)
	}
}
