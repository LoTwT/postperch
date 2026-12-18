/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.canary-target",
  "name": "Canary Target",
  "version": "1.0.0",
  "role": "target",
  "entry": "canary-target.ts",
  "entry_lang": "ts",
  "exports": ["deliver", "testConnection"],
  "permissions": {
    "network": {
      "derive_hosts_from_config": ["webhook_url"],
      "allow_public_redirects": false,
      "allow_loopback_config": true
    },
    "secrets": ["webhook_token", "hmac_secret"],
    "auth_bindings": [
      {
        "secret_ref": "webhook_token",
        "from_config_key": "webhook_url",
        "methods": ["POST"],
        "header_name": "Authorization",
        "header_template": "Bearer {{secret}}"
      }
    ],
    "crypto_hmac_secrets": ["hmac_secret"]
  },
  "config_schema": {
    "type": "object",
    "required": ["webhook_url"],
    "properties": {
      "webhook_url": { "type": "string" }
    }
  },
  "limits": {
    "run_timeout_ms": 10000,
    "memory_limit_bytes": 33554432,
    "max_response_bytes": 1048576,
    "max_return_bytes": 1048576
  }
}
*/

interface DeliveryPayload {
  delivery_id: string;
  message_id: string;
  target_id: string;
  target_instance_id: string;
  config_revision: number;
  target_idempotency: string;
  request_id: string;
  attempt_count: number;
  max_attempts: number;
  created_at: string;
}

interface MessagePayload {
  id: string;
  source_id: string;
  external_id: string;
  kind: string;
  title: string;
  content: string;
  content_type: string;
  received_at: string;
}

export async function testConnection(_ctx: { instance_id: string }): Promise<Record<string, unknown>> {
  const webhookUrl = host.config.get("webhook_url") as string;
  if (!webhookUrl) {
    throw new Error("webhook_url config is required");
  }
  const resp = host.http.request({
    url: webhookUrl,
    method: "GET",
  });
  host.log("info", "canary-target testConnection status=" + resp.status);
  return {
    ok: resp.ok,
    status: resp.status,
  };
}

export async function deliver(
  delivery: DeliveryPayload,
  message: MessagePayload
): Promise<Record<string, unknown>> {
  const webhookUrl = host.config.get("webhook_url") as string;
  if (!webhookUrl) {
    return {
      outcome: "failed",
      error: { code: "missing_config", message: "webhook_url is not configured" },
    };
  }

  const bodyObj = {
    delivery_id: delivery.delivery_id,
    message_id: delivery.message_id,
    target_id: delivery.target_id,
    request_id: delivery.request_id,
    attempt_count: delivery.attempt_count,
    message: {
      id: message.id,
      source_id: message.source_id,
      external_id: message.external_id,
      kind: message.kind,
      title: message.title,
      content: message.content,
      content_type: message.content_type,
    },
  };
  const bodyStr = JSON.stringify(bodyObj);
  const signature = host.crypto.hmacSha256("hmac_secret", bodyStr);

  try {
    const resp = host.http.request({
      url: webhookUrl,
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        "X-PostPerch-Delivery-Id": delivery.delivery_id,
        "X-PostPerch-Signature-256": "sha256=" + signature,
      },
      body: bodyStr,
    });

    if (resp.ok) {
      let receiptBody: unknown = resp.body;
      try {
        receiptBody = JSON.parse(resp.body);
      } catch (_e) {
        // Keep plain text receipt body if upstream did not return JSON.
      }
      host.log("info", "canary-target delivered delivery_id=" + delivery.delivery_id);
      return {
        outcome: "delivered",
        receipt: {
          status: resp.status,
          delivery_id: delivery.delivery_id,
          response: receiptBody,
        },
      };
    }

    if (resp.status === 408 || resp.status === 429 || resp.status >= 500) {
      const retrySec = Number(resp.headers["retry-after"] || "0");
      const retryMs = Number.isFinite(retrySec) && retrySec > 0 ? retrySec * 1000 : 0;
      const errObj = {
        code: "http_" + resp.status,
        message: "upstream temporary error HTTP " + resp.status,
      };
      if (delivery.target_idempotency === "delivery_id") {
        const out: Record<string, unknown> = { outcome: "abandon", error: errObj };
        if (retryMs > 0) {
          out["retry_after_ms"] = retryMs;
        }
        return out;
      }
      return { outcome: "unknown", error: errObj };
    }

    return {
      outcome: "failed",
      error: {
        code: "http_" + resp.status,
        message: "upstream rejected delivery with HTTP " + resp.status,
      },
    };
  } catch (err: any) {
    const phase = String((err && err.error_phase) || "network_error");
    const mayHaveSent = Boolean(err && err.may_have_sent);
    const errObj = {
      code: phase,
      message: String((err && err.message) || err),
    };

    if (
      phase === "ssrf_blocked" ||
      phase === "domain_denied" ||
      phase === "redirect_blocked" ||
      phase === "tls_error"
    ) {
      if (mayHaveSent) {
        return { outcome: "unknown", error: errObj };
      }
      return { outcome: "failed", error: errObj };
    }
    if (!mayHaveSent && (phase === "dns" || phase === "connect_refused")) {
      if (delivery.target_idempotency === "delivery_id") {
        return { outcome: "abandon", error: errObj };
      }
      return { outcome: "failed", error: errObj };
    }
    if (phase === "response_too_large" || phase === "unsupported_encoding") {
      return { outcome: "unknown", error: errObj };
    }
    if (delivery.target_idempotency === "delivery_id") {
      return { outcome: "abandon", error: errObj };
    }
    return { outcome: "unknown", error: errObj };
  }
}
