# User guide

[阅读中文版](/custom/newapi-guide-zh)

This guide covers API access, groups and billing in the new console. The API root is `{{API_BASE_URL}}`. Your account pages determine the models, permissions and prices currently available to you.

## Overview

- [Dashboard](/dashboard): account balance and usage summary.
- [Model plaza](/model-plaza): models, available groups and pricing, if this entry is enabled.
- [API keys](/keys): create, copy and manage application credentials.
- [Usage](/usage): recorded requests, usage and charges.
- [Purchase](/purchase), [subscriptions](/subscriptions) and [redeem](/redeem): use only the options actually enabled by this site.

This guide and account-management pages require sign-in. Old documentation URLs, the old online-creation interface, automatic-group settings and historical task-plugin endpoints are not the new console's entry points.

An API key is a credential; billed tokens measure processed content. Never publish keys, passwords, private prompts or uploads in code, screenshots or support messages.

## Quick start

1. Open [sign in](/login) using the email confirmed in your migration notice. Do not register a second account to recover an old balance. Use the recovery method actually offered on the login page, or contact the administrator.
2. In [model plaza](/model-plaza), confirm the exact model ID, eligible group, API format and billing unit. If no group is available, resolve access first; do not recharge to try to unlock a model.
3. Check the balance on your [dashboard](/dashboard). Account balance, key spending limits and subscription allowances are different things.
4. Open [API keys](/keys), use its creation action, enter a recognizable name and select an authorized group that supports the model. Set spending, expiry or IP restrictions as needed.
5. Copy the complete saved key exactly as the console provides it. Do not add or remove `sk-`, and do not use an account password.
6. Start with the model-list check below. After authentication succeeds, confirm the price and send one small request from a compatible client.

For an imported key, verify its group, restrictions and expiry in the new console. A matching model or group name does not automatically preserve every capability across platforms.

## Connect an application

OpenAI-compatible clients usually take `{{API_BASE_URL}}/v1` as the Base URL. Clients asking for a server root take `{{API_BASE_URL}}`. Native Anthropic clients usually take the root and append `/v1/messages` themselves. Check the final URL and the protocol supported by your model; do not add `/v1` twice.

Paste only the complete credential into an API Key field. Hand-written OpenAI-compatible requests use `Authorization: Bearer YOUR_KEY`. Native Anthropic requests also require their own headers and message format: changing a URL alone does not convert the request body.

### Check the connection without generating content

Store the credential in the private local environment variable `SUB2API_API_KEY`, then run the command for your system once. This request generates no content and does not prove that every model's upstream is healthy. Never share the variable value or full authorization headers.

```bash
curl --fail-with-body "{{API_BASE_URL}}/v1/models" \
  -H "Authorization: Bearer ${SUB2API_API_KEY}"
```

```powershell
$headers = @{ Authorization = "Bearer $env:SUB2API_API_KEY" }
Invoke-RestMethod -Uri "{{API_BASE_URL}}/v1/models" -Headers $headers |
  ConvertTo-Json -Depth 10
```

In a successful response, each `data` entry's `id` is a model ID. An empty list means no models are currently visible; do not invent a name. Preserve capitalization, punctuation and version suffixes in client settings.

Generate content only when the model, group and client support the same API format. Text, image and audio endpoints are not interchangeable. A Chat Completions example cannot be reused unchanged for native Messages, Responses or image APIs. Generation can be billed. If a task ID is returned, query that existing task instead of submitting again to check progress.

## Models and groups

A group determines the key's models, routing and pricing. Account authorization and the group's model admission rules still apply. Seeing a model name does not grant every protocol, group or model variant.

Compare final prices with the same model, billing unit and request settings, not group multipliers alone. Input, output, caching and images can have different prices, and a public model may route to different providers.

To change groups, use an option currently offered by key management. If none is suitable, ask the administrator to check access. The old platform's `auto` order and cross-group retry controls are not user settings here.

Keys can be constrained by spending caps, rolling limits, expiry or IP rules. Removing one constraint neither adds funds nor grants unauthorized models. If a key leaks, disable or delete it immediately and replace it in every application; never reactivate a compromised credential.

## Balance and billing

Balance, key spending limits and subscription rights have separate owners. A subscription need not cover all groups, and an uncapped key does not make requests free. Admission also depends on funds, applicable entitlements and account status.

Before paying, review the settlement currency, payment amount and credited balance or plan rights on [purchase](/purchase). Old-platform numbers, currency symbols and another platform's quote do not establish a one-to-one conversion. Ask the administrator to reconcile migration balances and historical rights; do not make repeated payments to test them.

Use only payment methods actually offered by the site. If payment succeeds but funds or rights are missing, keep the order number, payment time and amount, then contact the published support channel. Do not pay the same order again. An old order's expiry alone does not prove that the payment provider has closed it.

Submit a valid site-issued code once at [redeem](/redeem) and check the result; never publish unused codes. Before purchasing a plan, check its group coverage, allowance, duration and balance-charge behavior on [subscriptions](/subscriptions).

Generation charges follow the applicable tariff and [usage records](/usage). Usage, raw cost and final charge can be separate fields; do not treat one as another. Historical payments, refunds or referral credits missing from the new request list are not grounds to credit them again. Historical task files follow the delivery method confirmed by the administrator; a new task's short-lived lookup URL is not a permanent file library.

## Troubleshooting

### 401 or invalid credential

Copy the complete key again from [API keys](/keys), then check its status and expiry. Confirm the request goes to this site and has one space after `Bearer`. A console login token or password is not an API key.

### 403, unavailable model or no available account

Check the group, exact model ID, protocol and account permissions. For IP restrictions, check the application's actual outgoing IP, not its private LAN address. A successful list request does not prove generation health. If settings are correct, contact the administrator rather than making repeated requests with random models.

### 404 or HTML instead of JSON

Inspect the full URL. It should not contain `/custom`, `/keys` or `/v1/v1`. Use an endpoint supported by the model, not a documentation URL or an old task-plugin endpoint.

### Balance, limit or parameter errors

Check account funds, key constraints and applicable subscriptions separately. Correct the field named by the error, including token limits, quantity, format or resolution. Do not use oversized requests or increased key limits to test funds.

### 429, timeout or upstream error

Reduce concurrency and follow any returned delay. Check [usage](/usage) and the request ID saved by your client first. Continue querying an accepted asynchronous task. Avoid unlimited retries: repeated generation can cause repeated charges.

For support, provide the time and time zone, model ID, request path, error and request ID; include the order number for payment issues. Remove keys, passwords, sensitive payment credentials and private content.
