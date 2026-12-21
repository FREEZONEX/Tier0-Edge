"""Persist and verify the Finder layout on the macOS-built image."""
import os
import subprocess
import sys

from ds_store import DSStore

root = os.path.realpath(sys.argv[1])
legacy = os.path.join(root, 'Tier0 Edge.app')
setup = os.readlink(legacy).split('/')[0]
assert os.path.isdir(os.path.join(root, setup))
assert os.path.isdir(legacy)
[readme] = [name for name in os.listdir(root) if name.endswith('.txt')]
locations = {setup: (150, 100), readme: (330, 100)}
store_path = os.path.join(root, '.DS_Store')

if '--verify' not in sys.argv[2:]:
    subprocess.run(['chflags', '-h', 'hidden', legacy], check=True)
    with DSStore.open(store_path, 'w+') as store:
        store['.']['vstl'] = ('type', b'icnv')
        store['.']['bwsp'] = {
            'WindowBounds': '{{180, 100}, {480, 220}}',
            'ShowToolbar': False, 'ShowStatusBar': False, 'ShowPathbar': False,
            'ShowSidebar': False, 'ShowTabView': False, 'ContainerShowSidebar': False,
            'SidebarWidth': 0,
        }
        store['.']['icvp'] = {
            'viewOptionsVersion': 1, 'backgroundType': 1,
            'backgroundColorRed': 1.0, 'backgroundColorGreen': 1.0, 'backgroundColorBlue': 1.0,
            'iconSize': 80.0, 'textSize': 14.0, 'labelOnBottom': True,
            'showItemInfo': False, 'showIconPreview': True,
            'arrangeBy': 'none', 'gridOffsetX': 0.0, 'gridOffsetY': 0.0, 'gridSpacing': 80.0,
        }
        for name, point in locations.items():
            store[name]['Iloc'] = point

with DSStore.open(store_path, 'r') as store:
    for name, point in locations.items():
        assert store[name]['Iloc'] == point
assert 'hidden' in subprocess.check_output(['ls', '-ldO', legacy], text=True).split()
print('Verified Finder layout and hidden update compatibility link')
