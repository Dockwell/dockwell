// SPDX-License-Identifier: AGPL-3.0-only

import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import {
  type AlertDeliveryOutcomeSchema,
  AlertDeliverySchema,
  AlertDeliveryOutcome_Code as Code,
  AlertDeliveryOutcome_Reason as Reason,
} from "@dockwell/api";
import { I18nProvider } from "@lingui/react";
import { render } from "@testing-library/react";
import { describe, expect, it } from "vitest";

import { activateLocale, i18n } from "../../app/i18n";
import { DeliveryWords } from "./DeliveryWords";
import { deliveryOutcome } from "./deliveryOutcome";

const messages: [MessageInitShape<typeof AlertDeliveryOutcomeSchema>, string, string][] = [
  [{ code: Code.SENT, status: 202 }, "The receiver accepted the message (202).", "接收方已接受消息（202）。"],
  [{ code: Code.PENDING }, "The message is waiting to be sent.", "消息正在等待发送。"],
  [
    { code: Code.RESOLVED_BEFORE_SEND },
    "The alert resolved before this message could go out.",
    "告警已在消息发出前解除。",
  ],
  [
    { code: Code.CHANNEL_REMOVED },
    "The channel was removed before this message could go out.",
    "渠道已在消息发出前移除。",
  ],
  [{ code: Code.UNREACHABLE }, "Dockwell couldn't reach the receiver.", "Dockwell 无法连接接收方。"],
  [
    { code: Code.RECEIVER_REFUSED, status: 403, receiverDetail: "Permission denied by webhook" },
    "The receiver refused the message (403).",
    "接收方拒绝了消息（403）。",
  ],
  [
    { code: Code.SIGN_IN_REFUSED, status: 535, connection: "alerts-mail" },
    "The mail server refused sign-in for alerts-mail (535).",
    "邮件服务器拒绝了连接 alerts-mail 的登录（535）。",
  ],
  [{ code: Code.TIMED_OUT }, "The receiver didn't answer in time.", "接收方未及时响应。"],
  [
    { code: Code.GAVE_UP, attempts: 4, lastAttempt: { code: Code.TIMED_OUT } },
    "Dockwell stopped trying after 4 attempts.",
    "Dockwell 尝试 4 次后停止发送。",
  ],
  [
    { code: Code.RATE_LIMITED, status: 429 },
    "The receiver rate limited this delivery (429).",
    "接收方对此消息限流（429）。",
  ],
  [
    { code: Code.ADDRESS_BLOCKED },
    "Dockwell blocked the receiver's address.",
    "Dockwell 已阻止向该接收方地址发送消息。",
  ],
  [
    { code: Code.TLS_CERTIFICATE_INVALID },
    "The receiver's TLS certificate couldn't be verified.",
    "无法验证接收方的 TLS 证书。",
  ],
  [{ code: Code.STARTTLS_UNAVAILABLE }, "The mail server didn't offer STARTTLS.", "邮件服务器未提供 STARTTLS。"],
  [
    { code: Code.SIGN_IN_REQUIRES_TLS },
    "Dockwell sends a password only over TLS, so it sent nothing.",
    "Dockwell 仅通过 TLS 发送密码，因此未发送消息。",
  ],
  [{ code: Code.SIGN_IN_UNAVAILABLE }, "The mail server didn't offer sign-in.", "邮件服务器未提供登录功能。"],
  [
    { code: Code.SIGN_IN_METHOD_UNSUPPORTED },
    "The mail server didn't offer a supported sign-in method.",
    "邮件服务器未提供受支持的登录方式。",
  ],
  [{ code: Code.INVALID_SENDER }, "The sender address is invalid.", "发件人地址无效。"],
  [{ code: Code.RECIPIENTS_REFUSED }, "The mail server refused every recipient.", "邮件服务器拒绝了所有收件人。"],
  [
    { code: Code.SOME_RECIPIENTS_REFUSED },
    "The mail server accepted the message for some recipients.",
    "邮件服务器仅接受了发给部分收件人的消息。",
  ],
  [{ code: Code.CONNECTION_MISSING }, "The channel's mail connection is missing.", "找不到此渠道的邮件连接。"],
  [
    { code: Code.CONNECTION_UNUSABLE },
    "Dockwell couldn't use the channel's mail connection.",
    "Dockwell 无法使用此渠道的邮件连接。",
  ],
  [{ code: Code.INVALID_URL }, "The channel's URL is invalid.", "渠道的网址无效。"],
  [
    { code: Code.UNSUPPORTED_CHANNEL },
    "Dockwell couldn't send through this type of channel.",
    "Dockwell 无法通过此类渠道发送消息。",
  ],
  [
    { code: Code.MESSAGE_UNWRITABLE },
    "Dockwell couldn't prepare the message, so it didn't send.",
    "Dockwell 无法准备消息，因此未能发送。",
  ],
  [
    { code: Code.RECEIVER_REPLY, receiverDetail: "Unexpected server response" },
    "The receiver said Unexpected server response",
    "接收方回复 Unexpected server response",
  ],
  [{ code: Code.UNDELIVERED }, "The message didn't go out.", "消息未发出。"],
  [{ code: Code.REPLY_TOO_LARGE }, "The receiver's reply was too large", "接收方的回复太大"],
];

describe.each(["en", "zh-CN"] as const)("delivery outcomes in %s", (locale) => {
  for (const [outcome, en, zh] of messages) {
    it(`words ${Code[outcome.code ?? 0]}`, async () => {
      await activateLocale(locale);
      const delivery = create(AlertDeliverySchema, { outcome, said: "Dockwell's old English" });
      const { container } = render(
        <I18nProvider i18n={i18n}>
          <DeliveryWords delivery={delivery} />
        </I18nProvider>,
      );
      expect(container).toHaveTextContent(locale === "en" ? en : zh);
      expect(container).not.toHaveTextContent(delivery.said);
      if (outcome.receiverDetail) {
        expect(container.querySelector('q[translate="no"]')).toHaveTextContent(outcome.receiverDetail);
      }
    });
  }

  it("words a known old row and labels ambiguous history without attributing it to the receiver", async () => {
    await activateLocale(locale);
    const skipped = create(AlertDeliverySchema, { said: "it resolved before this went" });
    const unknown = create(AlertDeliverySchema, { said: "Unexpected remote reply" });
    const { container } = render(
      <I18nProvider i18n={i18n}>
        <DeliveryWords delivery={skipped} />
        <DeliveryWords delivery={unknown} />
      </I18nProvider>,
    );
    expect(container).toHaveTextContent(
      locale === "en" ? "The alert resolved before this message could go out." : "告警已在消息发出前解除。",
    );
    expect(container).not.toHaveTextContent(skipped.said);
    expect(container).toHaveTextContent(locale === "en" ? "Recorded as" : "原记录");
    expect(container.querySelector("q")).toHaveTextContent(unknown.said);
    expect(container.querySelector('[translate="no"]')).toBeNull();
  });
});

it.each([
  "the server signs in with CRAM-MD5, and Dockwell with PLAIN or LOGIN, so it sent nothing",
  `the mail server for connection ${"x".repeat(156)} doesn't offe…`,
])("maps historical SMTP sign-in wording: %s", (said) => {
  const delivery = create(AlertDeliverySchema, { said });
  expect(deliveryOutcome(delivery).code).toBe(Code.SIGN_IN_METHOD_UNSUPPORTED);
});

it("maps a clipped legacy mail connection restriction to its specific address reason", () => {
  const said = `connection ${"x".repeat(63)} can't send alert email: the SMTP server can't be 169.254.169.254, as that's a link-local address, where a cloud keeps its met…`;
  const delivery = create(AlertDeliverySchema, { said });
  expect(deliveryOutcome(delivery).reason).toBe(Reason.ADDRESS_METADATA);
});

it("only exempts the receiver's quote from the Chinese wording check", async () => {
  await activateLocale("zh-CN");
  const delivery = create(AlertDeliverySchema, {
    outcome: { code: Code.RECEIVER_REFUSED, status: 403, receiverDetail: "Permission denied by webhook" },
  });
  const { container } = render(
    <I18nProvider i18n={i18n}>
      <DeliveryWords delivery={delivery} />
    </I18nProvider>,
  );
  expect(container).toHaveTextContent("接收方拒绝了消息（403）。请检查接收方的设置。");
  expect(container).toHaveTextContent("接收方回复");
  const quote = container.querySelector("q");
  expect(quote).toHaveTextContent(delivery.outcome?.receiverDetail ?? "");
  expect([...container.querySelectorAll('[translate="no"]')]).toEqual([quote]);
});

it("keeps distinct fixes for legacy shared mail and typed fleet addresses", async () => {
  await activateLocale("zh-CN");
  const shared = create(AlertDeliverySchema, {
    said: "connection alerts-mail is marked shared, because a connection alerts use serves no app. Add a dedicated mail connection",
  });
  const fleet = create(AlertDeliverySchema, {
    outcome: { code: Code.ADDRESS_BLOCKED, reason: Reason.ADDRESS_FLEET_NETWORK },
  });
  const { container } = render(
    <I18nProvider i18n={i18n}>
      <DeliveryWords delivery={shared} />
      <DeliveryWords delivery={fleet} />
    </I18nProvider>,
  );
  expect(container).toHaveTextContent("此邮件连接已开启共享。请添加专用于告警的邮件连接，或关闭此连接的共享。");
  expect(container).toHaveTextContent("接收方位于服务器组的专用网络。请使用其域名或此服务器所在网络的地址。");
  expect(container.querySelector("q")).toBeNull();
});

it("words the next try, hides an expired time and joins Chinese sentences without a stray space", async () => {
  await activateLocale("zh-CN");
  const pending = (offset: number, reason = Reason.UNSPECIFIED) =>
    create(AlertDeliverySchema, {
      outcome: {
        code: Code.PENDING,
        retryAt: timestampFromDate(new Date(Date.now() + offset)),
        lastAttempt: { code: Code.RATE_LIMITED, status: 429 },
        reason,
      },
    });
  const words = (delivery: ReturnType<typeof pending>) => (
    <I18nProvider i18n={i18n}>
      <DeliveryWords delivery={delivery} />
    </I18nProvider>
  );
  const { container, rerender } = render(words(pending(60_000)));
  expect(container).toHaveTextContent(/接收方对此消息限流（429）。Dockwell 将于 .*重试。/);
  rerender(words(pending(-60_000)));
  expect(container).toHaveTextContent("接收方对此消息限流（429）。Dockwell 将重试。");
  rerender(words(pending(60_000, Reason.WAIT_RATE_LIMIT)));
  expect(container).toHaveTextContent(/接收方对此消息限流（429）。Dockwell 将于 .*重试。/);
  rerender(words(pending(-60_000, Reason.WAIT_RATE_LIMIT)));
  expect(container).toHaveTextContent("接收方对此消息限流（429）。接收方解除限流后，Dockwell 将发送消息。");
  rerender(
    words(
      create(AlertDeliverySchema, {
        outcome: {
          code: Code.PENDING,
          reason: Reason.WAIT_RATE_LIMIT,
          retryAt: timestampFromDate(new Date(Date.now() + 60_000)),
        },
      }),
    ),
  );
  expect(container).toHaveTextContent(/Dockwell 将于 .*发送。/);
});
