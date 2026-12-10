import type { ApiErrorResponse, Message } from "../shared/types.js"

export interface BffErrorExtra {
  current_message?: Message
}

export class BffHttpError extends Error {
  readonly status: number
  readonly code: string
  readonly extra: BffErrorExtra | undefined

  constructor(
    status: number,
    code: string,
    message: string,
    extra?: BffErrorExtra,
  ) {
    super(message)
    this.name = "BffHttpError"
    this.status = status
    this.code = code
    this.extra = extra
  }

  toResponseBody(): ApiErrorResponse {
    return {
      error: {
        code: this.code,
        message: this.message,
        ...(this.extra?.current_message !== undefined
          ? { current_message: this.extra.current_message }
          : {}),
      },
    }
  }
}

export function mapCoreErrorToHttp(
  code: string,
  message: string,
): BffHttpError {
  switch (code) {
    case "invalid_argument":
      return new BffHttpError(400, "invalid_argument", message)
    case "not_found":
      return new BffHttpError(404, "not_found", message)
    case "conflict":
      return new BffHttpError(409, "conflict", message)
    case "claim_not_active":
      return new BffHttpError(502, "upstream_unexpected", message)
    default:
      return new BffHttpError(502, "bad_gateway", message)
  }
}
