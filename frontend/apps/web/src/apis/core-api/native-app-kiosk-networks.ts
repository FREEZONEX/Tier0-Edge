// Compare bit prefixes, so IPv6 spelling and non-octet boundaries do not
// change containment. The gateway independently validates the policy.
function privatePrefix(cidr: string) {
  const match = /^([\da-f.:]+)\/([1-9]\d{0,2})$/i.exec(cidr);
  if (!match) return;
  const address = match[1];
  const length = Number(match[2]);
  let bits: string;
  if (address.includes(':')) {
    // The browser's URL parser validates and canonicalizes compressed IPv6.
    let host: string;
    try {
      host = new URL('http://[' + address + ']').hostname.slice(1, -1);
    } catch {
      return;
    }
    if (!/^f[cd][\da-f]{2}:/.test(host) || length < 7) return;
    const [left, right] = host.split('::');
    const encode = (part: string) =>
      part
        .split(':')
        .map((word) => parseInt(word, 16).toString(2).padStart(16, '0'))
        .join('');
    const end = right ? encode(right) : '';
    bits = encode(left).padEnd(128 - end.length, '0') + end;
  } else {
    const octets = address.split('.').map(Number);
    if (octets.length !== 4 || octets.join('.') !== address || octets.some((v) => !Number.isInteger(v) || v > 255))
      return;
    const [a, b] = octets;
    const privateRange =
      (a === 10 && length >= 8) ||
      (a === 172 && b >= 16 && b <= 31 && length >= 12) ||
      (a === 192 && b === 168 && length >= 16);
    if (!privateRange) return;
    bits = octets.map((v) => v.toString(2).padStart(8, '0')).join('');
  }
  if (length > bits.length || bits.slice(length).includes('1')) return;
  return bits.length + ':' + bits.slice(0, length);
}

export function parseKioskNetworks(input: string) {
  const cidrs = input
    .split('\n')
    .map((line) => line.trim())
    .filter(Boolean);
  if (cidrs.length < 1 || cidrs.length > 16) return;
  const seen: string[] = [];
  for (const cidr of cidrs) {
    const prefix = privatePrefix(cidr);
    if (!prefix || seen.some((other) => prefix.startsWith(other) || other.startsWith(prefix))) return;
    seen.push(prefix);
  }
  return cidrs;
}
