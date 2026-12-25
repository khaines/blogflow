---
title: "Content Deploy Setup"
slug: "content-deploy-setup"
date: 2026-03-23
tags: ["deployment", "webhook", "ci-cd"]
description: "Configure automatic content deployment from a Git repository."
---
# Content Deploy Setup

How to configure automatic content deployment from a separate Git repository.

## Prerequisites
- A running BlogFlow instance with `sync.strategy: webhook` configured
- A separate Git repository for your blog content
- The webhook secret set on the server, in a file or in a variable ([Webhook secret](deployment-guide.md#webhook-secret))

## Setup Steps

### 1. Configure BlogFlow for webhook sync
In your BlogFlow `site.yaml`:
```yaml
sync:
  strategy: webhook
  webhook:
    path: /api/webhook
    branch_filter: main
```

Set the webhook secret:
```bash
export BLOGFLOW_WEBHOOK_SECRET="your-secret-here-min-32-chars!!!"
```

To keep the secret out of the environment, use a file instead: see [Webhook secret](deployment-guide.md#webhook-secret).

### 2. Add secrets to your content repository
In your content repo's GitHub Settings → Secrets:
- `BLOGFLOW_WEBHOOK_URL`: Your BlogFlow webhook URL (e.g., `https://blog.example.com/api/webhook`)
- `BLOGFLOW_WEBHOOK_SECRET`: Same secret as configured on the server

### 3. Copy the workflow
Copy `.github/workflows/content-deploy.yml` from the BlogFlow repo to your content repository's `.github/workflows/` directory.

### 4. Push content
Any push to the `main` branch will automatically trigger a content refresh on your BlogFlow instance.

## How it works
1. You push a content change to your content repo
2. GitHub Actions computes an HMAC-SHA256 signature using your shared secret
3. The workflow sends a POST to your BlogFlow webhook endpoint
4. BlogFlow verifies the signature, checks the branch, and triggers a content reload
5. Your blog updates within seconds

## After a reload

After a successful reload, BlogFlow serves the new content at once. A browser or a CDN in front of
BlogFlow can keep an old copy for longer. If a page must disappear at once, purge the CDN too.

## Troubleshooting
- **BlogFlow does not start, and the log contains `reading BLOGFLOW_WEBHOOK_SECRET_FILE`**: BlogFlow cannot read the secret file. This stops the start with every sync strategy, also if `BLOGFLOW_WEBHOOK_SECRET` is set. The end of the message gives the cause:
  - `no such file or directory`: the path is wrong, or the file is not mounted into the container
  - `permission denied`: BlogFlow's user cannot read the file. The container image runs as user 65532. In Kubernetes, set `fsGroup: 65532` in the pod's `securityContext`
  - `not a regular file`: the path leads to a directory. Docker can create an empty directory if the file that you mount does not exist on the host
  - `file too large`: the path leads to another file. The limit is 1 MiB
- **BlogFlow does not start, and the log contains `sync.webhook.secret: must be >= 32 bytes`**: The secret is missing or too short. An empty secret file also causes this, even if `BLOGFLOW_WEBHOOK_SECRET` is set. Version 0.1.0 ignores `BLOGFLOW_WEBHOOK_SECRET_FILE`: set `BLOGFLOW_WEBHOOK_SECRET` there
- **401 Unauthorized**: The sender and BlogFlow use different secrets, or the request has no valid signature. After you replaced the secret, check these in order:
  1. BlogFlow was restarted after the change. It applies the secret only when it starts
  2. The Git provider's webhook settings, or the `BLOGFLOW_WEBHOOK_SECRET` secret of your content repository, have the new value
  3. The log does not contain `both env var and _FILE variant set`. If it does, BlogFlow uses the file and ignores the variable
  4. With Docker Compose, `BLOGFLOW_WEBHOOK_SECRET` is not set in your shell. It overrides `.env`

  Then push again. GitHub does not send a refused delivery again automatically. See [Replace the webhook secret](deployment-guide.md#replace-the-webhook-secret)
- **404 Not Found**: Wrong webhook URL or webhook path not configured
- **429 Too Many Requests**: Rate limit exceeded; wait and retry
- **500 Internal Server Error**: BlogFlow failed to reload content; check server logs
