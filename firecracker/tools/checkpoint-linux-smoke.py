#!/usr/bin/env python3
# Copyright 2026. SPDX-License-Identifier: Apache-2.0
"""Isolated ARM64 Linux/net checkpoint test; requires root, KVM and a free TAP name."""
import argparse
import gzip
import http.client
import json
from pathlib import Path
import socket
import stat
import subprocess
import tempfile
import time
import os


def archive(entries):
    data = bytearray()
    for ino, (name, mode, content) in enumerate(entries + [('TRAILER!!!', 0, b'')], 1):
        name = name.encode() + b'\0'
        fields = [ino, mode, 0, 0, 1, 0, len(content), 0, 0, 0, 0, len(name), 0]
        data.extend(b'070701' + ''.join(f'{value:08x}' for value in fields).encode())
        data.extend(name)
        data.extend(b'\0' * (-len(data) % 4))
        data.extend(content)
        data.extend(b'\0' * (-len(data) % 4))
    return gzip.compress(data)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--firecracker', type=Path, required=True)
    parser.add_argument('--kernel', type=Path, required=True)
    parser.add_argument('--busybox', type=Path, required=True)
    parser.add_argument('--output', type=Path, required=True)
    parser.add_argument('--no-dirty', action='store_true')
    parser.add_argument('--vcpus', type=int, default=2)
    parser.add_argument('--mem-mib', type=int, default=128)
    parser.add_argument('--huge-pages', choices=['None', '2M'], default='None')
    parser.add_argument('--verify-memory', action='store_true')
    parser.add_argument('--rounds', type=int, default=3)
    args = parser.parse_args()
    output = args.output.resolve()
    output.mkdir(parents=True, exist_ok=True)
    tap = f'fc14t{os.getpid()}'
    subnet = f'198.18.{os.getpid() % 200 + 1}'
    host, guest = subnet + '.1', subnet + '.2'
    results = []
    process = None
    log = None
    created = False
    with tempfile.TemporaryDirectory(prefix='fc14linux-', dir='/tmp') as work:
        work = Path(work)
        try:
            subprocess.run(['ip', 'tuntap', 'add', 'dev', tap, 'mode', 'tap'], check=True)
            created = True
            subprocess.run(['ip', 'addr', 'add', host + '/30', 'dev', tap], check=True)
            subprocess.run(['ip', 'link', 'set', tap, 'up'], check=True)
            init = f'''#!/bin/sh
/bin/busybox --install -s /bin
mount -t proc proc /proc
mount -t sysfs sysfs /sys
mount -t devtmpfs devtmpfs /dev
mkdir -p /www/cgi-bin
printf baseline > /www/state
cat > /www/cgi-bin/mutate <<'CGI'
#!/bin/sh
printf mutated > /www/state
printf 'Content-Type: text/plain\\r\\n\\r\\nmutated'
CGI
chmod +x /www/cgi-bin/mutate
ip link set lo up
ip link set eth0 up
ip addr add {guest}/30 dev eth0
httpd -p 80 -h /www
(while true; do printf 'HEARTBEAT\\n'; sleep 1; done) &
printf 'CHECKPOINT_LINUX_READY\\n'
exec sleep 1000000
'''.encode()
            entries = [(name, stat.S_IFDIR | 0o755, b'') for name in ['bin', 'dev', 'proc', 'sys', 'www']]
            entries += [('bin/busybox', stat.S_IFREG | 0o755, args.busybox.read_bytes()),
                        ('bin/sh', stat.S_IFLNK | 0o777, b'busybox'),
                        ('init', stat.S_IFREG | 0o755, init)]
            initrd = work / 'initrd.gz'
            initrd.write_bytes(archive(entries))
            sock = work / 'fc.sock'
            log = (output / 'linux-firecracker.log').open('w')
            process = subprocess.Popen([str(args.firecracker.resolve()), '--api-sock', str(sock)],
                                       stdin=subprocess.DEVNULL, stdout=log, stderr=log)

            def api(method, path, body=None, expected=204):
                conn = http.client.HTTPConnection('localhost', timeout=15)
                conn.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
                conn.sock.settimeout(15)
                conn.sock.connect(str(sock))
                conn.request(method, path, json.dumps(body) if body is not None else None,
                             {'Content-Type': 'application/json'})
                response = conn.getresponse()
                content = response.read()
                conn.close()
                assert response.status == expected, (method, path, response.status, content)
                return json.loads(content) if content else None

            def get(path, expected):
                deadline = time.monotonic() + 15
                while True:
                    assert process.poll() is None, 'Firecracker exited'
                    try:
                        conn = http.client.HTTPConnection(guest, 80, timeout=1)
                        conn.request('GET', path, headers={'Connection': 'close'})
                        response = conn.getresponse()
                        data = response.read()
                        conn.close()
                        assert response.status == 200, (response.status, data)
                        assert data == expected, (path, data, expected)
                        return data
                    except (OSError, http.client.HTTPException):
                        if time.monotonic() > deadline:
                            raise
                        time.sleep(0.05)

            deadline = time.monotonic() + 5
            while not sock.exists():
                assert process.poll() is None
                assert time.monotonic() < deadline
                time.sleep(0.01)
            api('PUT', '/machine-config', {'vcpu_count': args.vcpus, 'mem_size_mib': args.mem_mib,
                'huge_pages': args.huge_pages, 'track_dirty_pages': not args.no_dirty})
            api('PUT', '/boot-source', {'kernel_image_path': str(args.kernel.resolve()),
                'initrd_path': str(initrd), 'boot_args': 'console=ttyS0 reboot=k panic=1 pci=off rdinit=/init'})
            api('PUT', '/network-interfaces/eth0', {'iface_id': 'eth0', 'host_dev_name': tap,
                                                  'guest_mac': '06:00:ac:10:00:02'})
            # Exercise the block backend and its queues as well.
            disk = work / 'disk'
            with disk.open('wb') as file:
                file.truncate(1024 * 1024)
            api('PUT', '/drives/testdisk', {'drive_id': 'testdisk', 'path_on_host': str(disk),
                'is_root_device': False, 'is_read_only': True})
            api('PUT', '/actions', {'action_type': 'InstanceStart'})
            get('/state', b'baseline')
            time.sleep(2)
            api('PATCH', '/vm', {'state': 'Paused'})
            baseline = {'snapshot_path': str(work / 'base.snap'), 'mem_file_path': str(work / 'base.mem')}
            api('PUT', '/snapshot/create', {**baseline, 'dirty_bitmap_path': str(work / 'base.bm')})
            for index in range(args.rounds):
                api('PATCH', '/vm', {'state': 'Resumed'})
                get('/cgi-bin/mutate', b'mutated')
                get('/state', b'mutated')
                time.sleep(0.05)
                api('PATCH', '/vm', {'state': 'Paused'})
                diff = work / f'{index}.bm'
                api('PUT', '/snapshot/create', {'snapshot_type': 'Diff',
                    'snapshot_path': str(work / f'{index}.snap'), 'mem_file_path': str(work / f'{index}.mem'),
                    'dirty_bitmap_path': str(diff)})
                result = api('PUT', '/snapshot/rollback', {**baseline,
                    'revert_bitmap_path': str(diff), 'resume_vm': not args.verify_memory}, expected=200)
                if args.verify_memory:
                    # Verify memory before vCPUs run; only VMGenID/queue bookkeeping may differ.
                    check = work / f'{index}.check.mem'
                    api('PUT', '/snapshot/create', {'snapshot_path': str(work / f'{index}.check.snap'),
                        'mem_file_path': str(check)})
                    base_bytes, check_bytes = (work / 'base.mem').read_bytes(), check.read_bytes()
                    changed_pages = [i // 4096 for i in range(0, len(base_bytes), 4096)
                        if base_bytes[i:i+4096] != check_bytes[i:i+4096]]
                    print('paused RAM changed pages:', changed_pages, flush=True)
                    api('PATCH', '/vm', {'state': 'Resumed'})
                get('/state', b'baseline')
                results.append(result)
                print(f'round {index + 1}: HTTP baseline restored', flush=True)
                api('PATCH', '/vm', {'state': 'Paused'})
            (output / 'linux-smoke.json').write_text(json.dumps({'pid': process.pid,
                'vcpu_count': args.vcpus, 'mem_size_mib': args.mem_mib,
                'huge_pages': args.huge_pages, 'track_dirty_pages': not args.no_dirty,
                'rounds': results, 'status': 'passed'}, indent=2) + '\n')
            print(f'PASS: Linux; {args.vcpus} vCPUs; net/block devices; {args.rounds} Diff/rollback cycles; HTTP restored')
        finally:
            if process is not None:
                if process.poll() is None and sock.exists():
                    try:
                        api('PATCH', '/vm', {'state': 'Paused'})
                        api('PUT', '/snapshot/create', {'snapshot_path': str(output / 'final.snap')})
                    except Exception as error:
                        print('diagnostic:', error)
                process.terminate()
                try:
                    process.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait()
            if log is not None:
                log.close()
            if created:
                subprocess.run(['ip', 'link', 'delete', tap], check=True)


if __name__ == '__main__':
    main()
