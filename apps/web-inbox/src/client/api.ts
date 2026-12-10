import type {
  ApiErrorResponse,
  DeliveryCreateRequest,
  DeliveryCreateResponse,
  DeliveryGetResponse,
  DeliveryListResponse,
  DeliveryStatus,
  HealthResponse,
  Message,
  MessageGetResponse,
  MessageListResponse,
  MessageReadResponse,
  MessageTriageRequest,
  MessageTriageResponse,
  ReadStatus,
  TargetsResponse,
  TriageActor,
  TriageStatus,
} from "../shared/types.js"

export class ApiClientError extends Error {
  readonly status: number
  readonly code: string
  readonly currentMessage: Message | undefined
  /**
   * True when the error cannot prove the core rejected the write
   * (network failure, unparseable response, or any 5xx including 502/503/504).
   */
  readonly isUncertainOutcome: boolean

  constructor(options: {
    status: number
    code: string
    message: string
    currentMessage?: Message
    isUncertainOutcome?: boolean
  }) {
    super(options.message)
    this.name = "ApiClientError"
    this.status = options.status
    this.code = options.code
    this.currentMessage = options.currentMessage
    this.isUncertainOutcome = options.isUncertainOutcome ?? false
  }
}

async function requestJson<T>(input: string, init?: RequestInit): Promise<T> {
  let response: Response
  try {
    response = await fetch(input, init)
  } catch (error) {
    throw new ApiClientError({
      status: 0,
      code: "network_error",
      message:
        error instanceof Error ? error.message : "网络请求失败，请核对提交结果",
      isUncertainOutcome: true,
    })
  }

  const isServerError = response.status >= 500
  let parsed: unknown
  try {
    parsed = (await response.json()) as unknown
  } catch {
    if (!response.ok) {
      throw new ApiClientError({
        status: response.status,
        code: "http_error",
        message: `请求失败 (${response.status})`,
        isUncertainOutcome: isServerError,
      })
    }
    throw new ApiClientError({
      status: response.status,
      code: "invalid_response",
      message: "服务端返回了无法解析的响应",
      isUncertainOutcome: true,
    })
  }

  if (!response.ok) {
    const errPayload = parsed as Partial<ApiErrorResponse>
    const code = errPayload.error?.code ?? "http_error"
    const message = errPayload.error?.message ?? `请求失败 (${response.status})`
    throw new ApiClientError({
      status: response.status,
      code,
      message,
      ...(errPayload.error?.current_message !== undefined
        ? { currentMessage: errPayload.error.current_message }
        : {}),
      isUncertainOutcome: isServerError,
    })
  }

  return parsed as T
}

export function fetchHealth(): Promise<HealthResponse> {
  return requestJson<HealthResponse>("/api/health")
}

export function fetchTargets(): Promise<TargetsResponse> {
  return requestJson<TargetsResponse>("/api/targets")
}

export interface ListMessagesQuery {
  triage_status?: TriageStatus
  triaged_by?: TriageActor
  read_status?: ReadStatus
  source_id?: string
  label?: string
  limit?: number
  cursor?: string
}

export function fetchMessages(
  query: ListMessagesQuery,
): Promise<MessageListResponse> {
  const params = new URLSearchParams()
  if (query.triage_status !== undefined) {
    params.set("triage_status", query.triage_status)
  }
  if (query.triaged_by !== undefined) {
    params.set("triaged_by", query.triaged_by)
  }
  if (query.read_status !== undefined) {
    params.set("read_status", query.read_status)
  }
  if (query.source_id !== undefined && query.source_id.trim().length > 0) {
    params.set("source_id", query.source_id.trim())
  }
  if (query.label !== undefined && query.label.trim().length > 0) {
    params.set("label", query.label.trim())
  }
  if (query.limit !== undefined) {
    params.set("limit", String(query.limit))
  }
  if (query.cursor !== undefined) {
    params.set("cursor", query.cursor)
  }
  const qs = params.toString()
  return requestJson<MessageListResponse>(
    qs.length > 0 ? `/api/messages?${qs}` : "/api/messages",
  )
}

export function fetchMessage(messageId: string): Promise<MessageGetResponse> {
  return requestJson<MessageGetResponse>(
    `/api/messages/${encodeURIComponent(messageId)}`,
  )
}

export function setMessageRead(
  messageId: string,
  read: boolean,
): Promise<MessageReadResponse> {
  return requestJson<MessageReadResponse>(
    `/api/messages/${encodeURIComponent(messageId)}/read`,
    {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ read }),
    },
  )
}

export function triageMessage(
  messageId: string,
  payload: MessageTriageRequest,
): Promise<MessageTriageResponse> {
  return requestJson<MessageTriageResponse>(
    `/api/messages/${encodeURIComponent(messageId)}/triage`,
    {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify(payload),
    },
  )
}

export function createDelivery(
  payload: DeliveryCreateRequest,
): Promise<DeliveryCreateResponse> {
  return requestJson<DeliveryCreateResponse>("/api/deliveries", {
    method: "POST",
    headers: { "content-type": "application/json" },
    body: JSON.stringify(payload),
  })
}

export interface ListDeliveriesQuery {
  status?: DeliveryStatus
  target_id?: string
  message_id?: string
  limit?: number
  cursor?: string
}

export function fetchDeliveries(
  query: ListDeliveriesQuery,
): Promise<DeliveryListResponse> {
  const params = new URLSearchParams()
  if (query.status !== undefined) {
    params.set("status", query.status)
  }
  if (query.target_id !== undefined && query.target_id.trim().length > 0) {
    params.set("target_id", query.target_id.trim())
  }
  if (query.message_id !== undefined && query.message_id.trim().length > 0) {
    params.set("message_id", query.message_id.trim())
  }
  if (query.limit !== undefined) {
    params.set("limit", String(query.limit))
  }
  if (query.cursor !== undefined) {
    params.set("cursor", query.cursor)
  }
  const qs = params.toString()
  return requestJson<DeliveryListResponse>(
    qs.length > 0 ? `/api/deliveries?${qs}` : "/api/deliveries",
  )
}

export function fetchDelivery(
  deliveryId: string,
): Promise<DeliveryGetResponse> {
  return requestJson<DeliveryGetResponse>(
    `/api/deliveries/${encodeURIComponent(deliveryId)}`,
  )
}
