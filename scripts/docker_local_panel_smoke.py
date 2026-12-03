"""Exercise the opt-in local panel with isolated test data on Desktop/Linux Docker.

--config-only checks Compose rendering without a running Docker daemon. The live
test requires an already-built frostagent:local image and never uses user data.
"""

import argparse
import copy
import http.client
import json
import os
import re
import socket
import subprocess
import tempfile
import time
import uuid
from pathlib import Path

from docker_ws_smoke import UPGRADE, check_adapter_websocket, check_management_websocket


SOCKET_PATH = '/run/frostagent-panel/management.sock'
HELPER_IMAGE = 'python:3.13-alpine'
SERVICES = ('frostagent', 'local-panel-origin', 'local-panel')
TOKEN = 'synthetic-local-panel-token'
BEARER = {'Authorization': 'Bearer ' + TOKEN}


def command(*args, env=None):
    return subprocess.check_output(args, text=True, encoding='utf-8', env=env).strip()


def render(root, project, local=True, panel_port=8088, target_port=11024):
    env = {**os.environ, 'FROSTAGENT_PANEL_PORT': str(panel_port),
           'FROSTAGENT_PANEL_TARGET_PORT': str(target_port)}
    args = ('docker', 'compose', '-p', project, '--env-file', os.devnull,
            '-f', str(root / 'compose.yaml'))
    if local:
        args += ('-f', str(root / 'compose.local.yaml'))
    return json.loads(command(*args, 'config', '--format', 'json', env=env))


def validate_test_data_mount(config):
    """A generated volume name is not sufficient if it aliases real host data."""
    app = config['services']['frostagent']
    mounts = app.get('volumes', [])
    expected = {'type': 'volume', 'source': 'frostagent-data', 'target': '/app/data'}
    if len(mounts) != 1:
        raise ValueError('smoke app must mount only its generated frostagent-data volume')
    mount = mounts[0]
    if ({key: mount.get(key) for key in expected} != expected or
            set(mount) - {*expected, 'volume'} or mount.get('volume')):
        raise ValueError('smoke app data mount must be an unmodified named volume, never a host bind')
    if app.get('volumes_from'):
        raise ValueError('smoke app must not inherit mounts from another container')
    volume = config['volumes']['frostagent-data']
    if (volume.get('external') or 'driver_opts' in volume or
            volume.get('driver', 'local') != 'local'):
        raise ValueError('smoke data volume must use the local driver without options or external storage')


def validate_config(base, local, panel_port=8088, target_port=11024):
    """Reject topology changes that would silently widen the trust boundary."""
    validate_test_data_mount(base)
    validate_test_data_mount(local)
    assert set(base['services']) == {'frostagent'}
    assert set(local['services']) == set(SERVICES)
    assert local['services']['frostagent'] == base['services']['frostagent'], \
        'local panel must not modify the app, adapter network, ports or data mount'
    assert local['volumes']['frostagent-data'] == base['volumes']['frostagent-data']
    assert set(local['volumes']) == {'frostagent-data', 'local-panel-socket'}
    origin = local['services']['local-panel-origin']
    ingress = local['services']['local-panel']
    assert origin['network_mode'] == 'service:frostagent'
    assert not origin.get('networks') and not origin.get('ports')
    assert origin['depends_on']['frostagent']['restart']
    assert origin['entrypoint'] == ['/bin/sh', '-ec']
    assert str(origin['environment']['FROSTAGENT_PANEL_TARGET_PORT']) == str(target_port)
    origin_command = '\n'.join(origin['command'])
    assert 'UNIX-LISTEN:' + SOCKET_PATH in origin_command
    assert ',unlink-early,mode=0600,fork' in origin_command
    assert 'TCP4:127.0.0.1:' in origin_command
    assert not re.search(r'TCP\d?-LISTEN:', origin_command, re.IGNORECASE), \
        'origin must never open a management listener on the adapter network'
    assert ingress['depends_on']['local-panel-origin']['restart']
    assert set(ingress['networks']) == {'local-panel'}
    assert not ingress.get('network_mode')
    ports = ingress['ports']
    assert len(ports) == 1
    assert ports[0]['host_ip'] == '127.0.0.1'
    assert int(ports[0]['published']) == panel_port and int(ports[0]['target']) == 11024
    assert ports[0]['protocol'] == 'tcp'
    assert ingress['command'][1] == 'UNIX-CONNECT:' + SOCKET_PATH
    assert 'TCP4-LISTEN:11024' in ingress['command'][0]
    for service in (origin, ingress):
        assert re.fullmatch(r'alpine/socat:[^@]+@sha256:[0-9a-f]{64}', service['image'])
        assert service['user'] == '10001:10001'
        assert service['read_only'] and service['init']
        assert service['cap_drop'] == ['ALL']
        assert 'no-new-privileges:true' in service['security_opt']
        assert not service.get('privileged') and not service.get('cap_add')
        assert len(service['volumes']) == 1
        mount = service['volumes'][0]
        assert mount['source'] == 'local-panel-socket'
        assert mount['target'] == '/run/frostagent-panel'
        assert mount['volume']['nocopy']
    assert ingress['volumes'][0]['read_only']
    network = local['networks']['local-panel']
    assert not network.get('internal'), 'internal-only bridges suppress port publication'
    assert network['driver'] == 'bridge'
    assert network['driver_opts']['com.docker.network.bridge.enable_icc'] == 'false'
    volume = local['volumes']['local-panel-socket']
    assert volume['driver'] == 'local'
    assert volume['driver_opts']['type'] == volume['driver_opts']['device'] == 'tmpfs'
    options = set(volume['driver_opts']['o'].split(','))
    assert {'uid=10001', 'gid=10001', 'mode=0700', 'nosuid', 'nodev', 'noexec'} <= options


def http_request(host, port, path='/', payload=None, headers=None, method=None):
    """Use direct sockets, never HTTP proxy environment variables."""
    connection = None
    try:
        connection = socket.create_connection((host, port), timeout=3)
        data = json.dumps(payload).encode() if payload is not None else b''
        fields = {'Host': f'127.0.0.1:{port}', 'Connection': 'close',
                  'Content-Type': 'application/json', 'Content-Length': str(len(data))}
        fields.update(headers or {})
        method = method or ('POST' if payload is not None else 'GET')
        request = f'{method} {path} HTTP/1.1\r\n'
        request += ''.join(f'{key}: {value}\r\n' for key, value in fields.items()) + '\r\n'
        connection.sendall(request.encode() + data)
        response = http.client.HTTPResponse(connection)
        response.begin()
        body = '' if response.status == 101 else response.read().decode()
        return {'status': response.status, 'body': body}
    except (OSError, http.client.HTTPException):
        return {'status': 0, 'body': ''}
    finally:
        if connection is not None:
            connection.close()


PEER_REQUEST = r"""
import http.client, json, socket, sys
request = json.load(sys.stdin)
try:
    connection = socket.create_connection((request['host'], request['port']), timeout=2)
    headers = {'Host': '127.0.0.1:11024', 'Connection': 'close'}
    headers.update(request.get('headers', {}))
    data = 'GET ' + request['path'] + ' HTTP/1.1\r\n'
    data += ''.join(key + ': ' + value + '\r\n' for key, value in headers.items()) + '\r\n'
    connection.sendall(data.encode())
    response = http.client.HTTPResponse(connection)
    response.begin()
    print(json.dumps({'status': response.status}))
    connection.close()
except (OSError, http.client.HTTPException):
    print(json.dumps({'status': 0}))
"""


def peer_request(container, host, port, path='/api/instances', headers=None):
    result = subprocess.run(('docker', 'exec', '-i', container, 'python', '-c', PEER_REQUEST),
                            input=json.dumps({'host': host, 'port': port, 'path': path,
                                              'headers': headers or {}}),
                            text=True, encoding='utf-8', capture_output=True, check=True,
                            timeout=12)
    return json.loads(result.stdout)['status']


def probe_peer_management(container, host, port, *, token_required=False, token=TOKEN):
    """Observe trusted peer reachability; enforce an explicitly enabled token."""
    route = f'{container[:12]} -> {host}:{port}'
    status = peer_request(container, host, port, headers=None)
    if status == 0:
        print(f'OBSERVED: {route} unreachable; peer authentication not exercised', flush=True)
        return False
    expected = 401 if token_required else 200
    assert status == expected, \
        f'{route}: unexpected management HTTP status {status} without a token (expected {expected})'
    if token_required:
        status = peer_request(container, host, port, headers={'Authorization': 'Bearer ' + token})
        assert status == 200, f'{route}: correct token returned HTTP {status}, expected 200'
        status = peer_request(container, host, port, headers={
            'Authorization': 'Bearer incorrect-synthetic-token'})
        assert status == 401, f'{route}: wrong token returned HTTP {status}, expected 401'
        print(f'PASS: {route} reachable; correct token accepted, missing/wrong tokens rejected', flush=True)
    else:
        print(f'OBSERVED: {route} reachable without a token (trusted local container)', flush=True)
    return True


def inspect(container):
    return json.loads(command('docker', 'inspect', container))[0]


def wait_ready(read):
    deadline = time.monotonic() + 60
    last_status = None
    while time.monotonic() < deadline:
        result = read('/')
        last_status = result['status']
        if result['status'] == 200:
            assert '<html' in result['body'].lower(), 'embedded frontend missing'
            return result['body']
        time.sleep(0.25)
    raise AssertionError(f'local panel did not become ready (last HTTP status: {last_status})')


def wait_websocket(read):
    deadline = time.monotonic() + 60
    last_status = None
    while time.monotonic() < deadline:
        last_status = read()['status']
        if last_status == 101:
            return
        time.sleep(0.25)
    raise AssertionError(f'adapter did not become ready (last HTTP status: {last_status})')


def adapter_target_port(config):
    ports = [port for port in config['services']['frostagent'].get('ports', [])
             if int(port['target']) != 11024]
    if len(ports) != 1 or ports[0].get('protocol', 'tcp') != 'tcp':
        raise ValueError('smoke requires exactly one published TCP adapter port')
    target = int(ports[0]['target'])
    if not 1 <= target <= 65535:
        raise ValueError('adapter target must be a valid TCP port')
    return target


def published_ports(compose, adapter_port):
    # Docker may allocate a different ephemeral host port when a container restarts.
    ports = []
    for service, target in (('local-panel', 11024), ('frostagent', adapter_port)):
        address = command(*compose, 'port', service, str(target))
        assert address.startswith('127.0.0.1:'), address
        ports.append(int(address.rsplit(':', 1)[1]))
    print(f'Published test ports: panel={ports[0]}, adapter={ports[1]}', flush=True)
    return tuple(ports)


def prepare_test_config(config, project, ports=None):
    """Only generated smoke resources may be created or removed by this script."""
    # Recheck here even when exercise() is called without the CLI config checks.
    validate_test_data_mount(config)
    assert re.fullmatch(r'frostagent-local-smoke-[0-9a-f]{12}', project)
    for kind in ('volumes', 'networks'):
        for resource in config[kind].values():
            assert not resource.get('external')
            assert resource['name'].startswith(project + '_')
    for name, service in config['services'].items():
        assert not service.get('container_name')
        service['restart'] = 'no'
        for port in service.get('ports', []):
            # Keep the independent direct-management mapping ephemeral when
            # restoring the adapter's previous host port after a restart.
            port['published'] = '0' if name == 'frostagent' and int(port['target']) == 11024 \
                else str((ports or {}).get(name, 0))
    return config


def enable_local_token(api, instance_id):
    # Credentials use SettingsService; global backup/import deliberately excludes them.
    assert api(f'/instances/{instance_id}/frostagent.v1.SettingsService/UpdateEnvVar',
               {'key': 'MCP_CONTROL_TOKEN', 'value': TOKEN}).get('success')
    bearer = {'Authorization': 'Bearer ' + TOKEN}
    settings = api('/api/instances/global/backup/settings', headers=bearer)
    assert not settings['settings'].get('MCP_CONTROL_TOKEN'), 'backup exposed the control token'
    settings['settings']['MCP_ENFORCE_LOCAL_TOKEN'] = 'true'
    assert api('/api/instances/global/import/settings', settings, headers=bearer).get('success')


def exercise(root):
    if not __debug__:
        raise RuntimeError('Live smoke requires Python assertions; run without -O or PYTHONOPTIMIZE')
    project = 'frostagent-local-smoke-' + uuid.uuid4().hex[:12]
    config = prepare_test_config(render(root, project), project)
    config['services']['frostagent']['image'] = os.environ.get('FROSTAGENT_SMOKE_IMAGE', 'frostagent:local')
    config['services']['frostagent'].setdefault('environment', {})['FROSTAGENT_BOOTSTRAP_CONTROL_TOKEN'] = \
        'synthetic-local-panel-bootstrap-token'
    adapter_port = adapter_target_port(config)
    operating_system = command('docker', 'info', '--format', '{{.OperatingSystem}}')
    desktop = 'docker desktop' in operating_system.lower()
    command('docker', 'image', 'inspect', config['services']['frostagent']['image'])
    helpers = []
    with tempfile.TemporaryDirectory(prefix=project + '-') as temporary:
        path = Path(temporary) / 'compose.json'
        path.write_text(json.dumps(config), encoding='utf-8')
        compose = ('docker', 'compose', '-p', project, '-f', str(path))

        def container(service):
            return command(*compose, 'ps', '--quiet', service)

        def helper(suffix, network):
            args = ('docker', 'run', '--detach', '--name', project + '-' + suffix,
                    '--network', network)
            if not desktop:
                args += ('--add-host', 'host.docker.internal:host-gateway')
            identifier = command(*args, HELPER_IMAGE, 'sleep', '1800')
            helpers.append(identifier)
            return identifier

        try:
            command(*compose, 'up', '--detach', '--no-build')
            panel_port, ws_port = published_ports(compose, adapter_port)

            def read(endpoint='/', payload=None, headers=None):
                return http_request('127.0.0.1', panel_port, endpoint, payload, headers)

            management_token = 'synthetic-local-panel-bootstrap-token'

            def api(endpoint, payload=None, headers=None):
                result = read(endpoint, payload, {'Authorization': 'Bearer ' + management_token, **(headers or {})})
                assert result['status'] == 200, (endpoint, result)
                return json.loads(result['body'])

            html = wait_ready(read)
            asset = re.search(r'<script[^>]+src="([^"]+)"', html)
            assert asset and read(asset.group(1))['status'] == 200
            assert api('/api/instances')['instances'] == []
            assert read('/api/storage')['status'] == 401
            # Exercise the legacy saved-loopback layout. The default wildcard
            # listener and direct published-token path have their own smoke.
            saved = api('/api/instances/global/backup/settings')
            saved['settings']['LISTEN_ADDR'] = '127.0.0.1:11024'
            result = read('/api/instances/global/import/settings', saved, {'Authorization': 'Bearer ' + management_token})
            assert result['status'] in (0, 200), result
            wait_ready(read)
            for endpoint in ('/', '/api/instances', '/api/storage'):
                assert read(endpoint, headers={'Host': 'attacker.example'})['status'] == 403
                assert read(endpoint, headers={'Origin': 'https://attacker.example'})['status'] == 403

            default_network = config['networks']['default']['name']
            panel_network = config['networks']['local-panel']['name']
            peer = helper('adapter-peer', default_network)
            panel_peer = helper('panel-peer', panel_network)
            network = json.loads(command('docker', 'network', 'inspect', default_network))[0]
            gateway = network['IPAM']['Config'][0]['Gateway']
            desktop_gateway = command('docker', 'exec', peer, 'python', '-c',
                                      "import socket; print(socket.gethostbyname('host.docker.internal'))")

            def check_topology_and_peer_access(target_port=11024, *, token_required=True):
                app = container('frostagent')
                actual = inspect(app)
                assert actual['HostConfig']['PortBindings']['11024/tcp'][0]['HostIp'] == '127.0.0.1'
                assert not actual['HostConfig']['PortBindings'].get('18080/tcp')
                origin = inspect(container('local-panel-origin'))
                assert origin['HostConfig']['NetworkMode'] == 'container:' + app
                app_namespace = command('docker', 'exec', app, 'readlink', '/proc/self/ns/net')
                origin_namespace = command('docker', 'exec', origin['Id'], 'readlink', '/proc/self/ns/net')
                assert origin_namespace == app_namespace, 'origin is attached to a stale network namespace'
                ingress = inspect(container('local-panel'))
                ingress_ip = ingress['NetworkSettings']['Networks'][panel_network]['IPAddress']
                assert ingress_ip
                assert set(ingress['NetworkSettings']['Networks']) == {panel_network}
                assert not any(m['Destination'] == '/app/data' for m in ingress['Mounts'])
                for service in ('local-panel-origin', 'local-panel'):
                    assert command(*compose, 'exec', '-T', service, 'id', '-u') == '10001'
                # FA itself retains a loopback-only management listener. The
                # relay is a separate, trusted-container access path.
                for host, port in (('frostagent', target_port), ('frostagent', 18080)):
                    assert peer_request(peer, host, port) == 0, \
                        f'FA management listener is not loopback-only at {host}:{port}'
                for helper_id, host, port in ((peer, ingress_ip, 11024), (peer, gateway, panel_port),
                                              (peer, desktop_gateway, panel_port),
                                              (panel_peer, ingress_ip, 11024)):
                    probe_peer_management(helper_id, host, port, token_required=token_required, token=management_token)

            check_topology_and_peer_access()
            created = api('/api/instances', {'name': 'Synthetic local panel smoke'})
            instance_id = created['id']
            assert api(f'/api/instances/{instance_id}/enable', {'enabled': True}).get('success')
            rpc = f'/instances/{instance_id}/frostagent.v1.SettingsService/ListEnvVars'
            assert read(rpc, {}, {'Authorization': 'Bearer ' + management_token})['status'] == 200
            for adapter in ('onebot',):
                endpoint = f'/instances/{instance_id}/ws/{adapter}'
                check_management_websocket(read, endpoint, token=management_token)
                check_adapter_websocket(lambda path, headers: http_request('127.0.0.1', ws_port, path, headers=headers), endpoint)
                check_adapter_websocket(lambda path, headers: {'status': peer_request(peer, 'frostagent', adapter_port, path, headers)}, endpoint)
            assert peer_request(peer, 'frostagent', adapter_port, '/api/storage') == 404
            print('PASS: host HTML/assets/API/RPC/WebSocket, adapter connectivity and relay topology')

            enable_local_token(api, instance_id)
            management_token = TOKEN
            assert read('/api/instances')['status'] == 401
            assert read(rpc, {})['status'] == 401
            assert read('/api/instances', headers={'Authorization': 'Bearer incorrect-synthetic-token'})['status'] == 401
            assert api('/api/instances', headers=BEARER)['instances'][0]['id'] == instance_id
            assert read(rpc, {}, BEARER)['status'] == 200
            check_topology_and_peer_access(token_required=True)
            for adapter in ('onebot',):
                check_management_websocket(read, f'/instances/{instance_id}/ws/{adapter}', token=TOKEN)
            before = api('/api/instances/global/backup/settings', headers=BEARER)
            print('PASS: explicit local token enforcement is not bypassed')

            command(*compose, 'stop', 'local-panel-origin')
            assert container('local-panel'), 'ingress should remain running for the failure-path check'
            assert read('/api/instances', headers=BEARER)['status'] == 0
            command(*compose, 'start', 'local-panel-origin')
            panel_port, ws_port = published_ports(compose, adapter_port)
            wait_ready(read)
            assert api('/api/instances/global/backup/settings', headers=BEARER) == before
            print('PASS: origin-only stop fails closed and restarts without changing settings')

            command(*compose, 'restart', 'local-panel-origin', 'local-panel')
            panel_port, ws_port = published_ports(compose, adapter_port)
            wait_ready(read)
            old_app = container('frostagent')
            # Preserve actual allocated host ports across full recreation.
            for service, port in (('local-panel', panel_port), ('frostagent', ws_port)):
                target = 11024 if service == 'local-panel' else adapter_port
                mapping = next(p for p in config['services'][service]['ports'] if int(p['target']) == target)
                mapping['published'] = str(port)
            path.write_text(json.dumps(config), encoding='utf-8')
            command(*compose, 'up', '--detach', '--no-build', '--force-recreate', *SERVICES)
            assert published_ports(compose, adapter_port) == (panel_port, ws_port), 'explicit ports changed on recreation'
            wait_ready(read)
            assert container('frostagent') != old_app
            check_topology_and_peer_access(token_required=True)
            instances = api('/api/instances', headers=BEARER)['instances']
            assert len(instances) == 1 and instances[0]['id'] == instance_id and instances[0]['enabled']
            assert api('/api/instances/global/backup/settings', headers=BEARER) == before
            print('PASS: restart/recreation rebinds the namespace and preserves instance/settings data')

            # The app's container ID may survive an out-of-band restart even when
            # its network namespace changes. Explicitly restart both relays to rejoin.
            app = container('frostagent')
            previous_namespace = command('docker', 'exec', app, 'readlink', '/proc/self/ns/net')
            command('docker', 'restart', app)
            assert container('frostagent') == app, 'docker restart unexpectedly replaced the app container'
            assert published_ports(compose, adapter_port) == (panel_port, ws_port), 'explicit ports changed on app restart'
            endpoint = f'/instances/{instance_id}/ws/onebot'
            wait_websocket(lambda: http_request('127.0.0.1', ws_port, endpoint, headers=UPGRADE))
            for adapter in ('onebot',):
                endpoint = f'/instances/{instance_id}/ws/{adapter}'
                check_adapter_websocket(lambda path, headers: {'status': peer_request(peer, 'frostagent', adapter_port, path, headers)}, endpoint)
            current_namespace = command('docker', 'exec', app, 'readlink', '/proc/self/ns/net')
            pending_status = read('/api/instances')['status']
            print(f'Out-of-band app restart: namespace {previous_namespace} -> {current_namespace}; '
                  f'panel unauthenticated HTTP status before relay recovery={pending_status}', flush=True)
            assert pending_status in (0, 401), 'app restart bypassed local token enforcement'
            command(*compose, 'restart', 'local-panel-origin', 'local-panel')
            assert published_ports(compose, adapter_port) == (panel_port, ws_port), 'explicit ports changed on relay recovery'
            wait_ready(read)
            assert container('frostagent') == app
            check_topology_and_peer_access(token_required=True)
            assert read('/api/instances')['status'] == 401
            assert read(rpc, {})['status'] == 401
            assert read('/api/instances', headers={'Authorization': 'Bearer incorrect-synthetic-token'})['status'] == 401
            assert read(rpc, {}, BEARER)['status'] == 200
            assert api('/api/instances', headers=BEARER)['instances'] == instances
            assert api('/api/instances/global/backup/settings', headers=BEARER) == before
            print('PASS: out-of-band same-container app restart recovers after relay restart; '
                  'namespace, adapters, topology, token enforcement and data verified')

            updated = copy.deepcopy(before)
            updated['settings']['LISTEN_ADDR'] = '127.0.0.1:8081'
            # A listener change may close this connection before its response is read.
            result = read('/api/instances/global/import/settings', updated, BEARER)
            assert result['status'] in (0, 200), result
            custom = prepare_test_config(render(root, project, target_port=8081), project,
                                         {'local-panel': panel_port, 'frostagent': ws_port})
            custom['services']['frostagent']['image'] = config['services']['frostagent']['image']
            assert adapter_target_port(custom) == adapter_port, 'management target changed adapter port'
            path.write_text(json.dumps(custom), encoding='utf-8')
            command(*compose, 'up', '--detach', '--no-build', '--force-recreate', *SERVICES)
            assert published_ports(compose, adapter_port) == (panel_port, ws_port), 'explicit ports changed on recreation'
            wait_ready(read)
            assert api('/api/instances/global/backup/settings', headers=BEARER) == updated
            check_topology_and_peer_access(target_port=8081, token_required=True)
            print('PASS: explicit target port follows existing SQL listener without rewriting settings')

            command(*compose, 'stop', 'local-panel', 'local-panel-origin')
            assert read('/api/instances', headers=BEARER)['status'] == 0
            endpoint = f'/instances/{instance_id}/ws/onebot'
            check_adapter_websocket(lambda path, headers: {'status': peer_request(peer, 'frostagent', adapter_port, path, headers)}, endpoint)
            command(*compose, 'up', '--detach', '--no-build', 'local-panel-origin', 'local-panel')
            assert published_ports(compose, adapter_port) == (panel_port, ws_port), 'explicit ports changed on start'
            wait_ready(read)
            assert api('/api/instances', headers=BEARER)['instances'][0]['id'] == instance_id
            check_topology_and_peer_access(target_port=8081, token_required=True)
            print('PASS: disabling/re-enabling the panel leaves the application and data intact')
        except BaseException:
            subprocess.run((*compose, 'ps', '--all'), check=False)
            subprocess.run((*compose, 'logs', '--no-color'), check=False)
            raise
        finally:
            for helper_id in helpers:
                subprocess.run(('docker', 'rm', '--force', helper_id), check=False)
            # Names were checked above and belong only to this generated test project.
            subprocess.run((*compose, 'down', '--volumes'), check=True)
    print('PASS: local panel live smoke on ' + operating_system)
    print('NOT EXECUTED: live Cloudflare authentication, real IM platforms, or LAN client probing')


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--config-only', action='store_true', help='no Docker daemon or containers required')
    parser.add_argument('--root', type=Path, default=Path(__file__).resolve().parents[1],
                        help='repository containing the Compose files')
    args = parser.parse_args()
    root = args.root.resolve()
    project = 'frostagent-local-config-check'
    base = render(root, project, local=False)
    validate_config(base, render(root, project))
    validate_config(base, render(root, project, panel_port=18088, target_port=8081),
                    panel_port=18088, target_port=8081)
    print('PASS: opt-in Compose topology, loopback publication, immutable relays and unchanged default/data')
    if args.config_only:
        print('NOT EXECUTED: live networking, application authentication, restart or persistence tests')
    else:
        exercise(root)


if __name__ == '__main__':
    main()
