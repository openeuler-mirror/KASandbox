<p align="center">
  <img width="100" src="https://raw.githubusercontent.com/e2b-dev/E2B/refs/heads/main/readme-assets/logo-circle.png" alt="e2b logo">
</p>

<h4 align="center">
  <a href="https://pypi.org/project/e2b/">
    <img alt="Last 1 month downloads for the Python SDK" loading="lazy" decoding="async" style="color:transparent;width:170px;height:18px" src="https://static.pepy.tech/personalized-badge/e2b?period=monthly&units=INTERNATIONAL_SYSTEM&left_color=BLACK&right_color=GREEN&left_text=PyPi%20Monthly%20Downloads">
  </a>  
</h4>


## What is E2B?
[E2B](https://www.e2b.dev/) is an open-source infrastructure that allows you to run AI-generated code in secure isolated sandboxes in the cloud. To start and control sandboxes, use our [JavaScript SDK](https://www.npmjs.com/package/e2b) or [Python SDK](https://pypi.org/project/e2b).

## KASandbox：Python SDK 源码安装

本仓的 `py-sdk/` 提供同步沙箱、异步沙箱和模板构建等接口。连接自建 KASandbox 环境时，请安装本仓 SDK，并按用户指南配置 API 地址和认证信息。

在 **KASandbox 仓库根目录**执行（Python >= 3.10、< 4.0）：

```bash
python3 -m venv ~/.venvs/kasandbox-sdk
source ~/.venvs/kasandbox-sdk/bin/activate
python -m pip install --upgrade pip
python -m pip install -e ./py-sdk
python -m pip check
python - <<'PY'
from importlib.metadata import version
import e2b
from e2b import Sandbox, AsyncSandbox, Template

print("e2b version:", version("e2b"))
print("e2b source:", e2b.__file__)
assert callable(Sandbox.create)
assert callable(AsyncSandbox.create)
assert callable(Template.build)
print("KASandbox SDK ready")
PY
```

如已进入 `py-sdk/` 目录，安装命令改为 `python -m pip install -e .`。无需开发模式时，去掉 `-e` 即可。`pip` 会安装依赖及所需的构建后端；仅设置 `PYTHONPATH` 不能代替安装。安装后运行程序应继续使用同一虚拟环境。

- [SDK 安装、wheel 构建和导入验证](../docs/zh/e2b_user_guide.md#445-python-sdk-源码安装)

基础沙箱操作只需 `e2b`；`e2b_code_interpreter` 仅在调用 `run_code()` 等代码解释器接口时需要。
安装或升级其他 SDK 包后，请重新验证 `e2b` 导入来源和 `python -m pip check` 结果。

## KASandbox SDK 接口说明

- [创建沙箱与常用接口](../docs/zh/e2b_user_guide.md#81-方式一sdk-创建)：创建、连接、命令执行、文件操作、超时设置和销毁。
- [模板构建接口与示例](../docs/zh/e2b_user_guide.md#73-构建模板)。
- [Checkpoint 接口、同步 / 异步示例和故障排查](../docs/zh/e2b_user_guide.md#85-checkpoint-创建与恢复)。
- [Checkpoint 模块结构与协议说明](e2b/checkpointd/README.md)。

## Run your first Sandbox

### 1. Install SDK

```
pip install e2b
```

### 2. Get your E2B API key
1. Sign up to E2B [here](https://e2b.dev).
2. Get your API key [here](https://e2b.dev/dashboard?tab=keys).
3. Set environment variable with your API key
```
E2B_API_KEY=e2b_***
```

### 3. Start a sandbox and run commands

```py
from e2b import Sandbox

with Sandbox.create() as sandbox:
    result = sandbox.commands.run('echo "Hello from E2B!"')
    print(result.stdout)  # Hello from E2B!
```

### 4. Code execution with Code Interpreter

If you need [`run_code()`](https://e2b.dev/docs/code-interpreting), install the [Code Interpreter SDK](https://github.com/e2b-dev/code-interpreter):

```
pip install e2b-code-interpreter
```

```py
from e2b_code_interpreter import Sandbox

with Sandbox.create() as sandbox:
    execution = sandbox.run_code("x = 1; x += 1; x")
    print(execution.text)  # outputs 2
```

### 5. Check docs
Visit [E2B documentation](https://e2b.dev/docs).

### 6. E2B cookbook
Visit our [Cookbook](https://github.com/e2b-dev/e2b-cookbook/tree/main) to get inspired by examples with different LLMs and AI frameworks.
