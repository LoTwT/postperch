/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.canary-source",
  "name": "Canary Source",
  "version": "1.0.0",
  "role": "source",
  "entry": "canary-source.ts",
  "entry_lang": "ts",
  "exports": ["sync", "testConnection"],
  "permissions": {
    "network": {
      "derive_hosts_from_config": ["feed_url"],
      "allow_public_redirects": false,
      "allow_loopback_config": true
    },
    "secrets": []
  },
  "config_schema": {
    "type": "object",
    "required": ["feed_url"],
    "properties": {
      "feed_url": { "type": "string" }
    }
  },
  "limits": {
    "run_timeout_ms": 15000,
    "memory_limit_bytes": 33554432,
    "max_response_bytes": 4194304,
    "max_return_bytes": 2097152
  }
}
*/

interface SyncContext {
  instance_id: string;
  checkpoint: { cursor?: string } | null;
  revision: number;
  trigger: string;
}

interface FeedItem {
  external_id: string;
  kind?: string;
  title: string;
  content: string;
  content_type?: string;
  occurred_at?: string;
  original_url?: string;
  metadata?: Record<string, unknown>;
}

interface FeedResponse {
  items?: FeedItem[];
  next_cursor?: string;
  next_delay_ms?: number;
  retry_after_ms?: number;
}

function appendQuery(baseUrl: string, key: string, val: string): string {
  const sep = baseUrl.indexOf("?") >= 0 ? "&" : "?";
  return baseUrl + sep + encodeURIComponent(key) + "=" + encodeURIComponent(val);
}

export async function testConnection(_ctx: { instance_id: string }): Promise<Record<string, unknown>> {
  const feedUrl = host.config.get("feed_url") as string;
  if (!feedUrl) {
    throw new Error("feed_url config is required");
  }
  const probeUrl = appendQuery(feedUrl, "probe", "1");
  const resp = host.http.request({
    url: probeUrl,
    method: "GET",
  });
  host.log("info", "canary-source testConnection status=" + resp.status);
  return {
    ok: resp.ok,
    status: resp.status,
  };
}

export async function sync(ctx: SyncContext): Promise<Record<string, unknown>> {
  const feedUrl = host.config.get("feed_url") as string;
  if (!feedUrl) {
    throw new Error("feed_url config is required");
  }

  let reqUrl = feedUrl;
  const cursor = ctx.checkpoint && ctx.checkpoint.cursor ? String(ctx.checkpoint.cursor) : "";
  if (cursor) {
    reqUrl = appendQuery(reqUrl, "cursor", cursor);
  }

  const headers: Record<string, string> = {};
  const savedEtag = host.kv.get("etag");
  if (savedEtag) {
    headers["If-None-Match"] = savedEtag;
  }

  const resp = host.http.request({
    url: reqUrl,
    method: "GET",
    headers,
  });

  if (resp.status === 304) {
    host.log("info", "canary-source 304 not modified");
    return {
      committed: 0,
      deduplicated: 0,
      revision: ctx.revision,
      next_delay_ms: 5000,
    };
  }

  if (resp.status === 429) {
    const retrySec = Number(resp.headers["retry-after"] || "5");
    const retryMs = Number.isFinite(retrySec) && retrySec > 0 ? retrySec * 1000 : 5000;
    host.log("warn", "canary-source rate limited retry_after_ms=" + retryMs);
    return {
      committed: 0,
      deduplicated: 0,
      revision: ctx.revision,
      retry_after_ms: retryMs,
    };
  }

  if (!resp.ok) {
    throw new Error("canary-source feed HTTP " + resp.status);
  }

  const etag = resp.headers["etag"];
  if (etag) {
    host.kv.set("etag", etag);
  }

  const payload = JSON.parse(resp.body) as FeedResponse;
  const items = Array.isArray(payload.items) ? payload.items : [];
  const messages = items.map((item) => ({
    external_id: item.external_id,
    kind: item.kind || "article",
    title: item.title,
    content: item.content,
    content_type: item.content_type || "text/plain",
    occurred_at: item.occurred_at,
    original_url: item.original_url,
    metadata: item.metadata,
  }));

  const nextCheckpoint = payload.next_cursor
    ? { cursor: payload.next_cursor }
    : ctx.checkpoint;

  const commitRes = host.commitBatch(messages, nextCheckpoint, {
    expected_revision: ctx.revision,
    expected_checkpoint: ctx.checkpoint,
    checkpoint_kv_key: "last_checkpoint",
  });

  host.log(
    "info",
    "canary-source committed=" + commitRes.committed + " rev=" + commitRes.revision
  );

  const out: Record<string, unknown> = {
    committed: commitRes.committed,
    deduplicated: commitRes.deduplicated,
    revision: commitRes.revision,
  };
  if (typeof payload.next_delay_ms === "number" && payload.next_delay_ms > 0) {
    out["next_delay_ms"] = payload.next_delay_ms;
  }
  if (typeof payload.retry_after_ms === "number" && payload.retry_after_ms > 0) {
    out["retry_after_ms"] = payload.retry_after_ms;
  }
  return out;
}
