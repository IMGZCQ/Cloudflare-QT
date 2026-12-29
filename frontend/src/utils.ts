// 拼接本地目标地址；IPv6 字面量需要加方括号，如 http://[::1]:8080
export function formatLocalTarget(scheme: string, host: string, port: number, path = ''): string {
  const h = host.includes(':') && !host.startsWith('[') ? `[${host}]` : host
  return `${scheme}://${h}:${port}${path}`
}

// 隧道地址脱敏：保留前 12 位和后 18 位，中间用 * 代替
// 示例：https://abc123***xyz789.trycloudflare.com
export function maskUrl(url: string): string {
  if (!url || url.length <= 30) return url
  return url.slice(0, 12) + '********' + url.slice(-14)
}
