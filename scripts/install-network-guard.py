#!/usr/bin/env python3
"""Install the optional Linux systemd network guard for one existing deployment."""
import argparse
import json
import os
from pathlib import Path
import shutil
import shlex
import subprocess
import sys


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('--directory', required=True, type=Path)
    p.add_argument('--container', required=True)
    args = p.parse_args()
    if sys.platform != 'linux' or os.geteuid() != 0 or not shutil.which('systemctl'):
        p.error('Linux systemd and root privileges are required')
    directory = args.directory.resolve()
    # Validate the exact deployment before installing a privileged boot service.
    info = json.loads(subprocess.check_output(['docker', 'inspect', args.container]))[0]
    labels = info['Config'].get('Labels') or {}
    if labels.get('com.docker.compose.service') != 'whatsapp-mcp' or Path(labels.get('com.docker.compose.project.working_dir', '')).resolve() != directory:
        p.error('Container does not belong to the requested WhatsApp MCP deployment')
    container_name = info['Name'].lstrip('/')
    existing = Path('/etc/whatsapp-mcp/network-guard.env')
    if existing.exists():
        values = dict(item.split('=', 1) for item in shlex.split(existing.read_text()) if '=' in item)
        if values.get('DEPLOY_DIR') != str(directory) or values.get('CONTAINER') != container_name:
            p.error('A network guard is already configured for another deployment')
    source = Path(__file__).resolve().parent
    helper = Path('/usr/local/libexec/whatsapp-mcp-network-guard')
    helper.parent.mkdir(parents=True, exist_ok=True)
    shutil.copyfile(source / 'repair-container-network.py', helper)
    helper.chmod(0o755)
    config = Path('/etc/whatsapp-mcp')
    config.mkdir(mode=0o700, exist_ok=True)
    env = config / 'network-guard.env'
    fd = os.open(env, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, 'w') as f:
        f.write('DEPLOY_DIR=' + json.dumps(str(directory)) + '\nCONTAINER=' + json.dumps(container_name) + '\n')
    env.chmod(0o600)
    unit = Path('/etc/systemd/system/whatsapp-mcp-network-guard.service')
    shutil.copyfile(source / unit.name, unit)
    unit.chmod(0o644)
    subprocess.run(['systemd-analyze', 'verify', str(unit)], check=True)
    subprocess.run(['systemctl', 'daemon-reload'], check=True)
    subprocess.run(['systemctl', 'enable', '--now', unit.name], check=True)
    print('Network guard installed for this deployment; no polling timer added')


if __name__ == '__main__':
    main()
