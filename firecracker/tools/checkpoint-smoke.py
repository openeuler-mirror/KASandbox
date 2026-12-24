#!/usr/bin/env python3
# Copyright 2026. SPDX-License-Identifier: Apache-2.0
"""ARM64 checkpoint smoke test using an isolated VM and the release seccomp policy."""
import argparse
import http.client
import json
from pathlib import Path
import socket
import struct
import subprocess
import tempfile
import time


def bitmap(path):
    data = path.read_bytes()
    magic, version, page, pages = struct.unpack_from('<4sIQQ', data)
    assert magic == b'FCDB' and version == 1
    words = struct.unpack_from(f'<{(pages + 63) // 64}Q', data, 24)
    assert len(data) == 24 + len(words) * 8
    return page, pages, words


def image():
    data = bytearray(84)
    struct.pack_into('<I', data, 0, 0x14000010)
    struct.pack_into('<QQ', data, 8, 0x80000, len(data))
    struct.pack_into('<I', data, 56, 0x644D5241)
    # x1=0x80200000; repeatedly increment a word in guest RAM.
    struct.pack_into('<5I', data, 64, 0xD2B00401, 0xF9400020,
                     0x91000400, 0xF9000020, 0x17FFFFFD)
    return data


def run(binary, directory, track):
    directory.mkdir(parents=True)
    kernel = directory / 'Image'
    kernel.write_bytes(image())
    sock = directory / 'fc.sock'
    log = (directory / 'firecracker.log').open('w')
    process = subprocess.Popen([str(binary), '--api-sock', str(sock)], stdout=log, stderr=log)
    calls = []

    def api(method, path, body=None, expected=None):
        conn = http.client.HTTPConnection('localhost', timeout=10)
        conn.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        conn.sock.settimeout(10)
        conn.sock.connect(str(sock))
        conn.request(method, path, json.dumps(body) if body is not None else None,
                     {'Content-Type': 'application/json'})
        response = conn.getresponse()
        data = response.read()
        conn.close()
        calls.append({'method': method, 'path': path, 'status': response.status})
        assert response.status == (expected or (200 if method == 'GET' else 204)), (
            method, path, response.status, data.decode(errors='replace'))
        return json.loads(data) if data else None

    def counter(path):
        with path.open('rb') as file:
            file.seek(0x200000)
            return struct.unpack('<Q', file.read(8))[0]

    try:
        deadline = time.monotonic() + 5
        while not sock.exists():
            assert process.poll() is None, 'Firecracker exited during startup'
            assert time.monotonic() < deadline, 'API socket timeout'
            time.sleep(0.01)
        api('PUT', '/machine-config', {'vcpu_count': 1, 'mem_size_mib': 16,
                                       'track_dirty_pages': track})
        api('PUT', '/boot-source', {'kernel_image_path': str(kernel)})
        api('GET', '/memory/dirty', expected=400)
        api('PUT', '/actions', {'action_type': 'InstanceStart'})
        api('GET', '/memory/dirty', expected=400)
        time.sleep(0.02)
        api('PATCH', '/vm', {'state': 'Paused'})
        info = api('GET', '/')
        base_state, base_mem, base_bm = [directory / name for name in ('base.snap', 'base.mem', 'base.bm')]
        api('PUT', '/snapshot/create', {'snapshot_type': 'Full', 'snapshot_path': str(base_state),
            'mem_file_path': str(base_mem), 'dirty_bitmap_path': str(base_bm)})
        base_count = counter(base_mem)
        assert base_count > 0, 'guest did not execute'
        page, pages, words = bitmap(base_bm)
        assert sum(word.bit_count() for word in words) == pages
        direct = api('GET', '/memory/dirty')['bitmap']
        assert direct == api('GET', '/memory/dirty')['bitmap']
        counter_page = 0x200000 // page
        assert direct[counter_page // 64] & (1 << (counter_page % 64))
        if not track:
            assert sum(word.bit_count() for word in direct) == pages
        rounds = []
        for index in range(3):
            api('PATCH', '/vm', {'state': 'Resumed'})
            time.sleep(0.02)
            api('PATCH', '/vm', {'state': 'Paused'})
            # Original direct-mem queries must not consume KVM writes needed
            # by a subsequent checkpoint, even across multiple epochs.
            direct = api('GET', '/memory/dirty')['bitmap']
            assert direct == api('GET', '/memory/dirty')['bitmap']
            live = directory / f'{index}.live.bm'
            api('PUT', '/snapshot/save-dirty-bitmap', {'path': str(live)})
            diff_state, diff_mem, diff_bm = [directory / f'{index}.{name}' for name in ('snap', 'mem', 'bm')]
            api('PUT', '/snapshot/create', {'snapshot_type': 'Diff', 'snapshot_path': str(diff_state),
                'mem_file_path': str(diff_mem), 'dirty_bitmap_path': str(diff_bm)})
            _, _, written = bitmap(diff_bm)
            assert written[0x200000 // page // 64] & (1 << (0x200000 // page % 64))
            assert bitmap(live)[2] == written
            after_diff = api('GET', '/memory/dirty')['bitmap']
            assert all((before & after) == before for before, after in zip(direct, after_diff))
            changed = counter(diff_mem)
            assert changed > base_count, 'guest counter did not advance'
            # Roll back after Diff cleared the epoch; supply its cumulative set.
            response = api('PUT', '/snapshot/rollback', {'snapshot_path': str(base_state),
                'mem_file_path': str(base_mem), 'revert_bitmap_path': str(diff_bm)}, expected=200)
            check = directory / f'{index}.restored.mem'
            api('PUT', '/snapshot/create', {'snapshot_path': str(directory / f'{index}.restored.snap'),
                'mem_file_path': str(check)})
            assert counter(check) == base_count
            after_rollback = api('GET', '/memory/dirty')['bitmap']
            assert all((before & after) == before for before, after in zip(direct, after_rollback))
            assert response['restored_pages'] > 0
            if not track:
                assert response['restored_pages'] == pages
            assert process.poll() is None
            rounds.append({'changed_counter': changed, 'restored_counter': counter(check), **response})
        return {'track_dirty_pages': track, 'instance_info': info, 'pid': process.pid,
                'baseline_counter': base_count, 'rounds': rounds, 'calls': calls}
    finally:
        process.terminate()
        try:
            process.wait(timeout=5)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait()
        log.close()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--firecracker', type=Path, required=True)
    parser.add_argument('--output', type=Path, required=True)
    args = parser.parse_args()
    output = args.output.resolve()
    output.mkdir(parents=True, exist_ok=True)
    # Keep AF_UNIX paths below Linux's 108-byte limit.
    with tempfile.TemporaryDirectory(prefix='fc114-', dir='/tmp') as scratch:
        try:
            results = [run(args.firecracker.resolve(), Path(scratch) / mode, track)
                       for mode, track in [('tracked', True), ('off', False)]]
        finally:
            for mode in ('tracked', 'off'):
                log = Path(scratch) / mode / 'firecracker.log'
                if log.exists():
                    (output / f'{mode}-firecracker.log').write_text(log.read_text())
    (output / 'release-smoke.json').write_text(json.dumps(results, indent=2) + '\n')
    print('PASS: release seccomp policy; Full/Diff/FCDB; 3 rollbacks each with tracking on/off')


if __name__ == '__main__':
    main()
