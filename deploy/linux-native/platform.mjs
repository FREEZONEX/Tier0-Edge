// Shared by package sealing and installed-package verification.
export function linuxArchitecture(arch = process.arch) {
  if (['x64', 'x86_64', 'amd64'].includes(arch)) return 'amd64';
  if (['arm64', 'aarch64'].includes(arch)) return 'arm64';
  throw Error(`Unsupported Linux architecture: ${arch}`);
}

export function assertLinuxELF(bytes, arch, name) {
  const machine = linuxArchitecture(arch) === 'amd64' ? 62 : 183;
  if (bytes.length < 64 || bytes.subarray(0, 4).toString('hex') !== '7f454c46' ||
      bytes[4] !== 2 || bytes[5] !== 1 || bytes.readUInt16LE(18) !== machine) {
    throw Error(`Not Linux ${linuxArchitecture(arch)} ELF64: ${name}`);
  }
}
