export type ErrorCode =
  | "invalid_argument"
  | "not_found"
  | "conflict"
  | "claim_not_active"

export class PostPerchError extends Error {
  readonly code: ErrorCode

  constructor(code: ErrorCode, message: string) {
    super(message)
    this.name = "PostPerchError"
    this.code = code
  }
}

export function invalidArgument(message: string): PostPerchError {
  return new PostPerchError("invalid_argument", message)
}

export function notFound(message: string): PostPerchError {
  return new PostPerchError("not_found", message)
}

export function conflict(message: string): PostPerchError {
  return new PostPerchError("conflict", message)
}

export function claimNotActive(message: string): PostPerchError {
  return new PostPerchError("claim_not_active", message)
}
