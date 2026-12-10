/**
 * Monotonic request tracker for preventing stale async responses from
 * overwriting newer selections, filters, or paginated views.
 */
export interface RequestToken<TScope> {
  readonly id: number
  readonly scope: TScope
}

export interface RequestTracker<TScope> {
  begin(scope: TScope): RequestToken<TScope>
  invalidate(): void
  isCurrent(
    token: RequestToken<TScope>,
    currentScope?: TScope,
    scopeEquals?: (a: TScope, b: TScope) => boolean,
  ): boolean
}

export function createRequestTracker<TScope>(): RequestTracker<TScope> {
  let latestId = 0
  return {
    begin(scope: TScope): RequestToken<TScope> {
      latestId += 1
      return { id: latestId, scope }
    },
    invalidate(): void {
      latestId += 1
    },
    isCurrent(
      token: RequestToken<TScope>,
      currentScope?: TScope,
      scopeEquals?: (a: TScope, b: TScope) => boolean,
    ): boolean {
      if (token.id !== latestId) {
        return false
      }
      if (currentScope !== undefined) {
        return scopeEquals !== undefined
          ? scopeEquals(token.scope, currentScope)
          : Object.is(token.scope, currentScope)
      }
      return true
    },
  }
}
