'use strict';
const fs = require('node:fs');
const path = require('node:path');
const config = JSON.parse(process.argv[1]);
const overlaps = (left, right) => left === right || left.startsWith(right + '/') || right.startsWith(left + '/');
for (let index = 0; index < config.volumes.length; index += 1) {
  const volume = config.volumes[index];
  try {
    const ownData = volume.hostPath === config.ownData || volume.hostPath.startsWith(config.ownData + '/');
    if (!ownData && config.protected.some(root => overlaps(volume.hostPath, root))) {
      throw new Error('source overlaps installation or system directories');
    }
    let current = '/__tier0_host_root__';
    for (const component of volume.hostPath.split('/').filter(Boolean)) {
      current = path.join(current, component);
      if (fs.lstatSync(current).isSymbolicLink()) throw new Error('source contains a symbolic link');
    }
    if (!fs.statSync(current).isDirectory()) throw new Error('source must be a directory');
    fs.accessSync(volume.containerPath, volume.readOnly ? fs.constants.R_OK : fs.constants.R_OK | fs.constants.W_OK);
  } catch (error) {
    console.error(`App mount row ${index + 1}: ${error.message}`);
    process.exit(1);
  }
}
