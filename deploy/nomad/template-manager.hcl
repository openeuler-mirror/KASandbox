job "template-manager" {
  datacenters = ["${GCP_ZONE}"]
  type = "system"
  node_pool  = "${BUILD_NODE_POOL}"
  priority = 70

  group "template-manager" {

    network {
      port "template-manager" {
        static = "${TEMPLATE_MANAGER_PORT}"
      }
    }

    service {
      name = "template-manager"
      port = "${TEMPLATE_MANAGER_PORT}"

      check {
        type         = "grpc"
        name         = "health"
        interval     = "20s"
        timeout      = "5s"
        grpc_use_tls = false
        port         = "${TEMPLATE_MANAGER_PORT}"
      }
    }

    task "start" {
      driver = "raw_exec"
      kill_signal  = "SIGTERM"
      kill_timeout = "10m"
      resources {
        memory     = ${TEMPLATE_MANAGER_RESOURCES_MEMORY_MB}
        cpu        = ${TEMPLATE_MANAGER_RESOURCES_CPU_COUNT}
      }

      env {
        NODE_ID                       = "$${node.unique.name}"
        CONSUL_TOKEN                  = "${CONSUL_ACL_TOKEN}"
        GCP_DOCKER_REPOSITORY_NAME    = "${HARBOR_HOST}"
        API_SECRET                    = "${EDGE_API_SECRET}"
        OTEL_TRACING_PRINT            = "${OTEL_TRACING_PRINT}"
        ENVIRONMENT                   = "${ENVIRONMENT}"
        TEMPLATE_BUCKET_NAME          = "${TEMPLATE_BUCKET_NAME}"
        BUILD_CACHE_BUCKET_NAME       = "${BUILD_CACHE_BUCKET_NAME}"
        OTEL_COLLECTOR_GRPC_ENDPOINT  = "${OTEL_COLLECTOR_GRPC_ENDPOINT}"
        LOGS_COLLECTOR_ADDRESS        = "${LOGS_COLLECTOR_ADDRESS}"
        ORCHESTRATOR_SERVICES         = "orchestrator,template-manager"
        LOGS_COLLECTOR_PUBLIC_IP      = "${LOGS_COLLECTOR_PUBLIC_IP}"
        ALLOW_SANDBOX_INTERNET        = "${ALLOW_SANDBOX_INTERNET}"
        E2B_USE_HUGE_PAGES             = "${E2B_USE_HUGE_PAGES}"
        SHARED_CHUNK_CACHE_PATH       = "${SHARED_CHUNK_CACHE_PATH}"
        COMPRESS_ENABLED              = "${COMPRESS_ENABLED}"
        COMPRESS_TYPE                 = "${COMPRESS_TYPE}"
        COMPRESS_LEVEL                = "${COMPRESS_LEVEL}"
        E2B_VMM_NETNS_EXEC_HELPER     = "${E2B_VMM_NETNS_EXEC_HELPER}"
        E2B_USE_FC_NETNS_EXEC_HELPER  = "${E2B_USE_FC_NETNS_EXEC_HELPER}"
        # Orchestrator performance switches, from .env (empty: the program default)
        MAX_STARTING_INSTANCES_SCOPE     = "${MAX_STARTING_INSTANCES_SCOPE}"
        E2B_SNAPSHOT_SLOT_SCOPE_VM       = "${E2B_SNAPSHOT_SLOT_SCOPE_VM}"
        E2B_VMM_PREPARE_VM               = "${E2B_VMM_PREPARE_VM}"
        E2B_VMM_DIRECT_HELPER            = "${E2B_VMM_DIRECT_HELPER}"
        E2B_VMM_SLIM_MOUNT_NS            = "${E2B_VMM_SLIM_MOUNT_NS}"
        E2B_VMM_SPAWNER                  = "${E2B_VMM_SPAWNER}"
        E2B_FC_SETPGID                   = "${E2B_FC_SETPGID}"
        E2B_FC_NO_SECCOMP                = "${E2B_FC_NO_SECCOMP}"
        E2B_VMM_EXIT_NETPOLL             = "${E2B_VMM_EXIT_NETPOLL}"
        E2B_SLOT_DISABLE_IPV6            = "${E2B_SLOT_DISABLE_IPV6}"
        E2B_FW_KEEPER_CLOSE              = "${E2B_FW_KEEPER_CLOSE}"
        E2B_FW_STICKY_CONN               = "${E2B_FW_STICKY_CONN}"
        E2B_THROWAWAY_SLOT_RETURN_NOW    = "${E2B_THROWAWAY_SLOT_RETURN_NOW}"
        E2B_NBD_ASYNC_TEARDOWN           = "${E2B_NBD_ASYNC_TEARDOWN}"
        E2B_NBD_WRITE_BUF_POOL           = "${E2B_NBD_WRITE_BUF_POOL}"
        E2B_NBD_FAIL_FAST                = "${E2B_NBD_FAIL_FAST}"
        E2B_NBD_QUIET_DISCONNECT         = "${E2B_NBD_QUIET_DISCONNECT}"
        E2B_UFFD_MINOR_MAX_STARTING      = "${E2B_UFFD_MINOR_MAX_STARTING}"
        E2B_UFFD_PREFETCH_COPIERS        = "${E2B_UFFD_PREFETCH_COPIERS}"
        E2B_NUMA_SPREAD_WORKERS          = "${E2B_NUMA_SPREAD_WORKERS}"
        E2B_MEMFD_COPY_PWRITE            = "${E2B_MEMFD_COPY_PWRITE}"
        E2B_SKIP_UNCHANGED_MAX_BLOCKS    = "${E2B_SKIP_UNCHANGED_MAX_BLOCKS}"
        E2B_CACHE_META_SKIP_FSYNC        = "${E2B_CACHE_META_SKIP_FSYNC}"
        E2B_FS_STORE_LINK                = "${E2B_FS_STORE_LINK}"
        FC_PREGROW_STACK_KB              = "${FC_PREGROW_STACK_KB}"
        E2B_PAUSE_DEFER_FC_EXIT          = "${E2B_PAUSE_DEFER_FC_EXIT}"
        E2B_INPLACE_CHECKPOINT           = "${E2B_INPLACE_CHECKPOINT}"
        E2B_CHECKPOINT_EXPEDITE_EXPORT   = "${E2B_CHECKPOINT_EXPEDITE_EXPORT}"
        E2B_INHERIT_PREFETCH             = "${E2B_INHERIT_PREFETCH}"
        E2B_HARVEST_FAULT_ONLY           = "${E2B_HARVEST_FAULT_ONLY}"
        E2B_BUILD_KERNEL_CMDLINE_ARGS    = "${E2B_BUILD_KERNEL_CMDLINE_ARGS}"
        E2B_FF_OVERRIDES                 = "${E2B_FF_OVERRIDES_HCL}"
        GRPC_PORT                     = "${TEMPLATE_MANAGER_PORT}"
        GIN_MODE                      = "release"
        STORAGE_PROVIDER              = "${STORAGE_PROVIDER}"
        ARTIFACTS_REGISTRY_PROVIDER   = "${ARTIFACTS_REGISTRY_PROVIDER}"
        MINIO_ENDPOINT                = "${MINIO_ENDPOINT}"
        MINIO_ACCESS_KEY              = "${MINIO_ACCESS_KEY}"
        # 2026.30 没有内置默认密钥（KASandbox 二进制默认 minioadmin），用 MinIO 时必须传
        MINIO_SECRET_KEY              = "${MINIO_SECRET_KEY}"
        SSL_CERT_FILE                 = "${HARBOR_CERTS_DIR}/harbor.crt"
        # --- Mooncake ---
        GLOG_logtostderr              = "${GLOG_logtostderr}"
        MOONCAKE_LOCAL_HOSTNAME       = "$${attr.unique.network.ip-address}"
        MOONCAKE_MASTER_ADDR          = "${MOONCAKE_MASTER_ADDR}"
        MOONCAKE_METADATA_SERVER      = "${MOONCAKE_METADATA_SERVER}"
        MC_TCP_BIND_ADDRESS           = "$${attr.unique.network.ip-address}"
        MOONCAKE_LOCAL_BUFFER_SIZE    = "${MOONCAKE_LOCAL_BUFFER_SIZE}"
        MOONCAKE_GLOBAL_SEGMENT_SIZE  = "${MOONCAKE_GLOBAL_SEGMENT_SIZE}"
        MOONCAKE_PROTOCOL             = "${MOONCAKE_PROTOCOL}"
        MC_URMA_TRANS_MODE            = "${MC_URMA_TRANS_MODE}"
        MOONCAKE_DEVICE_NAME          = "${MOONCAKE_DEVICE_NAME}"
        MC_LOG_ENABLE                 = "${MC_LOG_ENABLE}"
        MC_LOG_DIR                    = "${MC_LOG_DIR}"
        MC_LOG_LEVEL                  = "${MC_LOG_LEVEL}"
        MC_STORE_LOCAL_HOT_CACHE_USE_SHM       = "${MC_STORE_LOCAL_HOT_CACHE_USE_SHM}"
        MC_STORE_LOCAL_HOT_BLOCK_SIZE          = "${MC_STORE_LOCAL_HOT_BLOCK_SIZE}"
        MC_STORE_LOCAL_HOT_ADMISSION_THRESHOLD = "${MC_STORE_LOCAL_HOT_ADMISSION_THRESHOLD}"
        MC_SLICE_SIZE                 = "${MC_SLICE_SIZE}"
        MC_WORKERS_PER_CTX            = "${MC_WORKERS_PER_CTX}"
        MC_MAX_WR                     = "${MC_MAX_WR}"
        MC_URMA_BONDING_MULTIPATH_ENABLE = "${MC_URMA_BONDING_MULTIPATH_ENABLE}"
        MC_UB_NUMA_AFFINITY_ENABLE         = "${MC_UB_NUMA_AFFINITY_ENABLE}"
        # 层文件（COPY）上传：入口复用 MOONCAKE_LOCAL_HOSTNAME + GRPC_PORT，CLI 直连本节点
        MOONCAKE_UPLOAD_SIGNING_SECRET  = "${MOONCAKE_UPLOAD_SIGNING_SECRET}"
        MOONCAKE_UPLOAD_MAX_BYTES       = "${MOONCAKE_UPLOAD_MAX_BYTES}"
     }

      config {
        command = "/bin/bash"
        args    = ["-c", " chmod +x /usr/bin/template-manager && /usr/bin/template-manager --port ${TEMPLATE_MANAGER_PORT}"]
      }
    }
  }
}
