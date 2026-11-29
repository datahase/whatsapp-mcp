#!/usr/bin/env python3
"""Boot-time recovery for one running Compose service with lost Docker networking.

No timers, image pulls, volume deletion, credential changes or global Docker
restart. Intentionally stopped containers remain stopped. Run as the deployment
owner or root; recovery snapshots contain secrets and are private.
"""
import argparse
import datetime
import json
import os
from pathlib import Path
import subprocess
import socket
import time
import errno


def inspect(name):
    return json.loads(subprocess.check_output(['docker', 'inspect', name], stderr=subprocess.DEVNULL))[0]


def attached(info):
    networks = info['NetworkSettings'].get('Networks', {})
    configured = info['HostConfig'].get('PortBindings') or {}
    actual = info['NetworkSettings'].get('Ports') or {}
    return (any(n.get('EndpointID') and n.get('IPAddress') for n in networks.values())
            and all(actual.get(port) for port, bindings in configured.items() if bindings))


def invariant(info):
    env = sorted(v for v in info['Config']['Env'] if not v.startswith('WHATSAPP_MCP_IMAGE='))
    mounts = sorted((m['Type'], m['Destination'], m.get('Name', ''), m['Source'], m['RW']) for m in info['Mounts'])
    return info['Image'], env, mounts, info['HostConfig']['Memory'], info['HostConfig']['NanoCpus']


def failed_network_start(info):
    state = info['State']
    return (state.get('Status') == 'created' and not state['Running']
            and 'network' in state.get('Error', '').lower()
            and info['HostConfig'].get('RestartPolicy', {}).get('Name') in ('always', 'unless-stopped'))


def address_ready(address):
    if address in ('', '0.0.0.0', '::'):
        return True
    family = socket.AF_INET6 if ':' in address else socket.AF_INET
    with socket.socket(family, socket.SOCK_STREAM) as probe:
        try:
            probe.bind((address, 0))
        except OSError as error:
            if error.errno == errno.EADDRNOTAVAIL:
                return False
            raise
    return True


def wait_for_addresses(info, timeout=120):
    addresses = {binding.get('HostIp', '') for bindings in (info['HostConfig'].get('PortBindings') or {}).values() for binding in (bindings or [])}
    deadline = time.monotonic() + timeout
    while not all(address_ready(address) for address in addresses):
        if time.monotonic() >= deadline:
            raise RuntimeError('Configured bind address did not become available')
        time.sleep(2)


def save_snapshot(directory, before):
    backup = directory / 'backups' / ('network-recovery-' + datetime.datetime.now(datetime.timezone.utc).strftime('%Y%m%dT%H%M%S%fZ'))
    backup.mkdir(parents=True, mode=0o700)
    os.chmod(backup, 0o700)
    fd = os.open(backup / 'container-before.json', os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(fd, 'w') as f:
        json.dump(before, f)
    return backup


def start_failed_container(directory, name, before):
    backup = save_snapshot(directory, before)
    wait_for_addresses(before)
    with open(backup / 'start.log', 'w') as log:
        os.chmod(log.name, 0o600)
        subprocess.run(['docker', 'start', name], stdout=log, stderr=log, check=True, timeout=30)
    deadline = time.monotonic() + 90
    while True:
        after = inspect(name)
        if invariant(before) != invariant(after):
            raise RuntimeError('Startup changed existing container settings')
        if after['State']['Running'] and attached(after) and after['State'].get('Health', {}).get('Status') == 'healthy':
            print('PASS started failed container after bind address became available; existing settings preserved')
            return
        if not after['State']['Running'] or time.monotonic() >= deadline:
            raise RuntimeError('Container did not become healthy after startup')
        time.sleep(2)


def repair(directory, name, service, check=False):
    directory = directory.resolve()
    before = inspect(name)
    failed_start = failed_network_start(before)
    if not before['State']['Running'] and not failed_start:
        print('Container intentionally stopped; no recovery performed')
        return
    if before['State']['Running'] and attached(before):
        print('PASS container network and published ports present; no changes')
        return
    if check:
        raise RuntimeError('Running container has lost network attachment or published ports')
    if before['HostConfig']['NetworkMode'] in ('host', 'none'):
        raise RuntimeError('Refusing recovery for a non-bridge deployment')
    labels = before['Config'].get('Labels') or {}
    if labels.get('com.docker.compose.service') != service:
        raise RuntimeError('Container does not match the requested Compose service')
    if Path(labels.get('com.docker.compose.project.working_dir', '')).resolve() != directory:
        raise RuntimeError('Compose deployment directory mismatch')
    if failed_start:
        start_failed_container(directory, name, before)
        return
    wait_for_addresses(before)
    env = dict(os.environ, WHATSAPP_MCP_IMAGE=before['Config']['Image'])
    config = json.loads(subprocess.check_output(['docker', 'compose', 'config', '--format', 'json'], cwd=directory, env=env, stderr=subprocess.DEVNULL))
    desired = config['services'][service]
    actual_env = dict(v.split('=', 1) for v in before['Config']['Env'])
    for key, value in desired.get('environment', {}).items():
        if key != 'WHATSAPP_MCP_IMAGE' and actual_env.get(key) != str(value):
            raise RuntimeError('Unapplied environment changes require explicit deployment')
    expected_mounts = []
    for mount in desired.get('volumes', []):
        if mount['type'] not in ('bind', 'volume'):
            continue
        source = mount.get('source', '')
        if mount['type'] == 'volume':
            source = config.get('volumes', {}).get(source, {}).get('name', source)
        expected_mounts.append((mount['type'], mount['target'], source, not mount.get('read_only', False)))
    current_mounts = [(m['Type'], m['Destination'], m.get('Name', m['Source']), m['RW']) for m in before['Mounts'] if m['Type'] in ('bind', 'volume')]
    if sorted(expected_mounts) != sorted(current_mounts):
        raise RuntimeError('Unapplied mount changes require explicit deployment')
    backup = save_snapshot(directory, before)
    # Pin the currently running image; never fetch or select a newer release.
    env = dict(os.environ, WHATSAPP_MCP_IMAGE=before['Config']['Image'])
    with open(backup / 'recreate.log', 'w') as log:
        os.chmod(log.name, 0o600)
        subprocess.run(['docker', 'compose', 'config', '--quiet'], cwd=directory, env=env, stdout=log, stderr=log, check=True, timeout=30)
        subprocess.run(['docker', 'compose', 'up', '-d', '--no-deps', '--no-build', '--pull', 'never', '--force-recreate', '--wait', '--wait-timeout', '120', service], cwd=directory, env=env, stdout=log, stderr=log, check=True, timeout=150)
    after = inspect(name)
    if invariant(before) != invariant(after):
        raise RuntimeError('Recovery changed image/settings/volume/limits; inspect private snapshot')
    if not attached(after) or after['State'].get('Health', {}).get('Status') != 'healthy':
        raise RuntimeError('Recovery did not restore healthy container networking')
    print('PASS restored networking; same image, environment, mounts and limits')


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('--directory', required=True, type=Path)
    p.add_argument('--container', required=True)
    p.add_argument('--service', default='whatsapp-mcp')
    p.add_argument('--check', action='store_true')
    args = p.parse_args()
    try:
        repair(args.directory.resolve(), args.container, args.service, args.check)
    except Exception:
        # Do not expose environment, inspect output or subprocess error bodies.
        print('Network recovery failed; inspect deployment private backups and Docker state')
        raise SystemExit(1)


if __name__ == '__main__':
    main()
