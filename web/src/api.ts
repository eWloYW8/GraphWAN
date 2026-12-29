export class APIError extends Error {
  status: number
  constructor(status: number, message: string) {
    super(message)
    this.status = status
  }
}
function combineSignal(
  signal: AbortSignal | undefined,
  timeoutMs: number,
): { signal: AbortSignal; cleanup: () => void } {
  if (!signal && typeof AbortSignal.timeout === 'function') {
    return { signal: AbortSignal.timeout(timeoutMs), cleanup: () => {} }
  }
  if (
    signal &&
    typeof AbortSignal.any === 'function' &&
    typeof AbortSignal.timeout === 'function'
  ) {
    return {
      signal: AbortSignal.any([signal, AbortSignal.timeout(timeoutMs)]),
      cleanup: () => {},
    }
  }
  const controller = new AbortController()
  const onAbort = () => controller.abort(signal?.reason)
  if (signal) {
    if (signal.aborted) {
      controller.abort(signal.reason)
      return { signal: controller.signal, cleanup: () => {} }
    }
    signal.addEventListener('abort', onAbort, { once: true })
  }
  const timer = setTimeout(
    () => controller.abort(new DOMException('The operation timed out.', 'TimeoutError')),
    timeoutMs,
  )
  return {
    signal: controller.signal,
    cleanup: () => {
      clearTimeout(timer)
      signal?.removeEventListener('abort', onAbort)
    },
  }
}
export async function request<T>(
  path: string,
  options: {
    method?: string
    body?: unknown
    csrf?: string
    revision?: number
    signal?: AbortSignal
    timeout?: number
  } = {},
): Promise<T> {
  const headers: Record<string, string> = {}
  if (options.body !== undefined) headers['Content-Type'] = 'application/json'
  if (options.csrf) headers['X-CSRF-Token'] = options.csrf
  if (options.revision !== undefined) headers['If-Match'] = `"${options.revision}"`
  const { signal, cleanup } = combineSignal(options.signal, options.timeout ?? 15000)
  try {
    const response = await fetch(`/api/v1${path}`, {
      method: options.method ?? 'GET',
      credentials: 'same-origin',
      headers,
      body: options.body === undefined ? undefined : JSON.stringify(options.body),
      signal,
    })
    if (response.status === 204) return undefined as T
    const data = await response.json().catch(() => {
      throw new APIError(
        response.status,
        [502, 503, 504].includes(response.status)
          ? 'Cannot reach the controller. Check the backend connection and retry.'
          : 'The server returned an unreadable response.',
      )
    })
    if (!response.ok)
      throw new APIError(response.status, data.error ?? `Request failed (${response.status})`)
    return data as T
  } finally {
    cleanup()
  }
}
export const errorText = (error: unknown) =>
  error instanceof Error ? error.message : 'Something went wrong. Please retry.'
