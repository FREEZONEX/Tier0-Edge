export function validateProductVersion(version) {
  if (!/^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$/.test(version)) {
    throw Error(`Invalid native PRODUCT_VERSION: ${version}; use X.Y.Z`);
  }
  return version;
}

export function parsePackageRevision(value) {
  if (!/^(0|[1-9]\d*)$/.test(value) || Number(value) > 0xffffffff) {
    throw Error('NATIVE_PACKAGE_REVISION must be an unsigned 32-bit integer');
  }
  return Number(value);
}
