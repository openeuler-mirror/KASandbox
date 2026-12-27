#!/bin/bash
set -euo pipefail

HOME="$PWD" ./bin/launch_cvd \
  --gpu_mode=guest_swiftshader \
  --extra_kernel_cmdline="arm64.nompam console=hvc0 androidboot.selinux=permissive damon_reclaim.enabled=Y damon_reclaim.min_age=60000000 damon_reclaim.quota_ms=100 damon_reclaim.quota_sz=1073741824 damon_reclaim.quota_reset_interval_ms=1000 damon_reclaim.wmarks_high=900 damon_reclaim.wmarks_mid=700 damon_reclaim.wmarks_low=200 damon_reclaim.skip_anon=Y damon_reclaim.wmarks_interval=5000000 page_reporting.page_reporting_order=5" \
  --extra_bootconfig_args="androidboot.boot_devices=7fc0000000.pcie" \
  --start_webrtc=true \
  --start_gnss_proxy=false \
  --enable_host_bluetooth=false \
  --enable_host_nfc=false \
  --report_anonymous_usage_stats=false \
  --enable_host_uwb=false \
  --netsim=false \
  --netsim_bt=false \
  --proxy_fastboot=false \
  --resume=false \
  --vm_manager=qemu_cli \
  --use_allocd=false \
  --cpus=4
