const TARGET_PENDING_URI_PREFIX = "postperch://targets/"
const TARGET_PENDING_URI_SUFFIX = "/pending"

/**
 * Known v0.2 coupling: parses configured targets from MCP `resources/list`
 * entries matching `postperch://targets/{encoded_target_id}/pending`,
 * decoding the target segment exactly once.
 */
export function parseTargetPendingResourceUri(uri: string): string | null {
  if (
    !uri.startsWith(TARGET_PENDING_URI_PREFIX) ||
    !uri.endsWith(TARGET_PENDING_URI_SUFFIX)
  ) {
    return null
  }
  const encoded = uri.slice(
    TARGET_PENDING_URI_PREFIX.length,
    uri.length - TARGET_PENDING_URI_SUFFIX.length,
  )
  if (encoded.length === 0 || encoded.includes("/")) {
    return null
  }
  try {
    const decoded = decodeURIComponent(encoded)
    if (decoded.trim().length === 0) {
      return null
    }
    return decoded
  } catch {
    return null
  }
}

export function extractConfiguredTargets(
  resources: readonly { uri: string }[],
): string[] {
  const seen = new Set<string>()
  const targets: string[] = []
  for (const resource of resources) {
    const targetId = parseTargetPendingResourceUri(resource.uri)
    if (targetId !== null && !seen.has(targetId)) {
      seen.add(targetId)
      targets.push(targetId)
    }
  }
  return targets
}
