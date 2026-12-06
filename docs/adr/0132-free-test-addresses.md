# 0132. Free test addresses for apps

- Status: Proposed
- Date: 2026-12-06

## Context

Someone trying an app on one server may have no DNS provider or domain. Access through a published IP and port alone gives the app no public HTTPS address.

## Decision

Add a domain offers a free test address when no DNS provider is connected. Dockwell plans a normal route and uses the app name and the chosen server's known public address. For example, `shop.203-0-113-10.sslip.io` embeds an IPv4 address with dashes. IPv6 uses dashes for colons, such as `shop.2001-db8--10.sslip.io`. Dockwell prefers IPv4 when both families have a known way in. The form offers to set a missing public address in place.

The default project's production environment uses the app name as its DNS label. Other environments append 12 hexadecimal digits from the app resource ID's SHA-256, shortening the app name to keep the label within 63 bytes. Apps with the same name in different projects or environments can then use the same server's public address. The sheet displays the hostname before review. The plan checks that the hostname still matches the preview.

The plan creates a separate route resource with the app's chosen port and ordinary automatic HTTPS. It writes no DNS records. The address is removed through the usual domain removal plan and stays in place when a custom domain is added.

## Consequences

The address relies on sslip.io's DNS and on the public certificate authority reaching the server. The normal domain state shows issuance progress or failure. A rate-limited test address offers **Add your own domain** for the same app. Caddy handles retry through the usual certificate flow. [Caddy ingress](0024-the-caddy-ingress-driver.md) [sslip.io](https://sslip.io/)

The rate-limit risk is real. Let's Encrypt counts certificates by registered domain using the Public Suffix List, where sslip.io is absent. The operator reports a raised shared limit and has recorded exhaustion. Per-host limits can also affect repeated reissuance. A domain you own provides an independent issuance quota. [Let's Encrypt rate limits](https://letsencrypt.org/docs/rate-limits/) [Public Suffix List](https://publicsuffix.org/list/public_suffix_list.dat) [sslip.io rate-limit incident](https://github.com/cunnie/sslip.io/issues/108)
