# 编译 openEuler ARM64 Guest 内核并在 AgentENV 中指定 Image

使用 [openEuler 6.6.0-145.3.34 源码](https://gitcode.com/openeuler/kernel/tree/6.6.0-145.3.34) 和 [Firecracker 官方 ARM64 6.1 配置](https://github.com/firecracker-microvm/firecracker/blob/4c4355622379786165d92128ee3c452cc8362fd1/resources/guest_configs/microvm-kernel-ci-aarch64-6.1.config) 编译。产物是未压缩的 ARM64 内核文件 `Image`，沙箱根文件系统仍由模板提供。已有 `Image` 时可直接从第 3 步开始。

## 1. 获取源码和初始配置

准备一台OS为 openEuler 24.03 LTS SP5版本的ARM机器。以下命令使用新目录，源码不打补丁。

```bash
dnf install -y git curl gcc make binutils bc flex bison perl python3 glibc-devel openssl-devel elfutils-libelf-devel
mkdir "$HOME/guest-kernel" &&
cd "$HOME/guest-kernel" &&
git clone --depth 1 --branch 6.6.0-145.3.34 \
  https://gitcode.com/openeuler/kernel.git linux &&
git -C linux rev-parse HEAD
```

确认提交为 `dfd87b8f89d1007136786ea633e421c37131afc4`。然后下载固定版本的 Firecracker 配置，校验通过后会显示 `guest.config: OK`。

```bash
cd "$HOME/guest-kernel" &&
REV=4c4355622379786165d92128ee3c452cc8362fd1 &&
curl -fL --retry 3 \
  "https://raw.githubusercontent.com/firecracker-microvm/firecracker/$REV/resources/guest_configs/microvm-kernel-ci-aarch64-6.1.config" \
  -o guest.config &&
echo "5c73202d00b5591ad987d9f808208a318e317fd32dbc17de613c5a93fabe2939  guest.config" | sha256sum -c -
```

## 2. 适配配置并编译 Image

`make olddefconfig` 按 openEuler 6.6 源码的配置规则适配初始配置，为新增选项采用默认值。**只需执行一次，无需手动修改配置。** 这份配置已启用 `CONFIG_DAMON_RECLAIM`，下面的 `grep` 用于确认适配后仍为 `y`。

```bash
cd "$HOME/guest-kernel" &&
mkdir out &&
cp guest.config out/.config &&
make -C linux ARCH=arm64 O="$PWD/out" LOCALVERSION=-145.3.34 olddefconfig &&
grep -x 'CONFIG_DAMON_RECLAIM=y' out/.config &&
make -C linux ARCH=arm64 O="$PWD/out" LOCALVERSION=-145.3.34 -j16 Image &&
cat out/include/config/kernel.release &&
file out/arch/arm64/boot/Image &&
sha256sum out/arch/arm64/boot/Image
```

最终配置为 `out/.config`，内核版本应为 `6.6.0-145.3.34`。将 **`$HOME/guest-kernel/out/arch/arm64/boot/Image`** 用于部署，记下上一步输出的 SHA256。无需执行 `make install` 或重启宿主机。

## 3. 在 AgentENV 中指定 Image

在运行 AgentENV Server 的主机上，将 `Image` 复制到服务可读的目录。跨机器部署时，先传输文件，再将 `IMG` 改为接收路径。若目标文件已存在，请另选目录并同步修改下方的 `image_path`。

```bash
IMG="$HOME/guest-kernel/out/arch/arm64/boot/Image"
sudo install -D -m 0644 "$IMG" /opt/agentenv/kernels/oe-6.6.0-145.3.34/Image &&
sha256sum /opt/agentenv/kernels/oe-6.6.0-145.3.34/Image
```

确认 SHA256 与编译时记录的一致。编辑服务实际读取的 TOML 文件，在已有的 `[kernel]` 段中设置 `image_path`。没有该段时再新增。

```toml
[kernel]
image_path = "/opt/agentenv/kernels/oe-6.6.0-145.3.34/Image"
```

**可选，启用 DAMON 回收并跳过匿名页。** 编译选项提供回收能力，启动参数控制是否启用。检查 `[firecracker]` 下的 `boot_args`，保留原有参数，补齐或更新以下两项。不要用这两项覆盖整条命令行。

```text
damon_reclaim.enabled=Y damon_reclaim.skip_anon=Y
```

如果启动脚本会自动生成 TOML，请修改生成配置的源文件。按现有启动方式选择以下一种操作。

## 4. 验证新内核

**用新模板名重新构建快照，再创建沙箱。** 旧快照保留了原内核的运行状态。进入新沙箱执行以下命令。

```bash
uname -r
cat /proc/cmdline
```

预期版本为 `6.6.0-145.3.34`。

