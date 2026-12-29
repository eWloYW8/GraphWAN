import ipaddr from 'ipaddr.js'
import type { Network, Node } from './model'

type ParsedCIDR = { kind: 'ipv4' | 'ipv6'; bits: number; value: bigint; mask: bigint }

function parseCIDR(raw: string): ParsedCIDR | undefined {
  try {
    const [addr, bits] = ipaddr.parseCIDR(raw)
    const bytes = addr.toByteArray()
    const width = bytes.length * 8
    const value = bytes.reduce((n, b) => (n << 8n) | BigInt(b), 0n)
    const shift = BigInt(width - bits)
    const mask = bits === 0 ? 0n : ((1n << BigInt(bits)) - 1n) << shift
    if ((value & mask) !== value) return undefined
    return { kind: addr.kind(), bits, value, mask }
  } catch {
    return undefined
  }
}

function overlaps(a: ParsedCIDR, b: ParsedCIDR) {
  if (a.kind !== b.kind) return false
  const shared = a.bits <= b.bits ? a.mask : b.mask
  return (a.value & shared) === (b.value & shared)
}

export function AutoRoutes({
  network,
  node,
  change,
}: {
  network: Network
  node: Node
  change: (network: Network) => void
}) {
  const overlay = parseCIDR(network.cidr)
  const own = (node.advertised_subnets ?? [])
    .map((s) => parseCIDR(s.prefix))
    .filter((p): p is ParsedCIDR => !!p)
  const advertised = new Map(
    network.nodes
      .filter((n) => n.id !== node.id)
      .flatMap((n) =>
        (n.advertised_subnets ?? []).flatMap((s) => {
          const parsed = parseCIDR(s.prefix)
          if (
            !parsed ||
            parsed.bits === 0 ||
            (overlay && (parsed.kind !== overlay.kind || overlaps(parsed, overlay))) ||
            own.some((o) => overlaps(parsed, o))
          )
            return []
          return [[s.prefix, n.name] as const]
        }),
      ),
  )
  const selected = node.auto_routes ?? []
  const prefixes = [...new Set([...advertised.keys(), ...selected])]
  return (
    <div className="advertised-subnets">
      <strong>Automatic subnet routes</strong>
      <p className="muted">
        Choose the advertised subnets this Agent should route through GraphWAN.
      </p>
      {prefixes.length === 0 && <p className="muted">No other node advertises a subnet.</p>}
      {prefixes.map((prefix) => (
        <label className="check" key={prefix}>
          <input
            type="checkbox"
            checked={selected.includes(prefix)}
            onChange={(e) =>
              change({
                ...network,
                nodes: network.nodes.map((n) =>
                  n.id === node.id
                    ? {
                        ...n,
                        auto_routes: e.target.checked
                          ? [...selected, prefix]
                          : selected.filter((p) => p !== prefix),
                      }
                    : n,
                ),
              })
            }
          />{' '}
          {prefix} — {advertised.get(prefix) ?? 'No longer advertised'}
        </label>
      ))}
    </div>
  )
}
