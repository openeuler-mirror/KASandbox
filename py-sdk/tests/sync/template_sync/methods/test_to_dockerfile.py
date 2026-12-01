import pytest

from e2b import Template


@pytest.mark.skip_debug()
def test_to_dockerfile():
    template = (
        Template()
        .from_ubuntu_image("24.04")
        .copy("README.md", "/app/README.md")
        .run_cmd('echo "Hello, World!"')
    )

    dockerfile = Template.to_dockerfile(template)

    expected_dockerfile = """FROM ubuntu:24.04
COPY README.md /app/README.md
RUN echo "Hello, World!"
"""
    assert dockerfile == expected_dockerfile


@pytest.mark.skip_debug()
def test_to_dockerfile_with_options():
    template = (
        Template()
        .from_ubuntu_image("24.04")
        .copy("README.md", "/app/README.md", user="root")
        .run_cmd('echo "Hello, World!"', user="root")
    )

    dockerfile = Template.to_dockerfile(template)

    expected_dockerfile = """FROM ubuntu:24.04
COPY README.md /app/README.md
RUN echo "Hello, World!"
"""
    assert dockerfile == expected_dockerfile


@pytest.mark.skip_debug()
def test_to_dockerfile_with_env_instructions():
    template = (
        Template()
        .from_ubuntu_image("24.04")
        .set_envs({"NODE_ENV": "production", "PORT": "8080"})
        .set_envs({"DEBUG": "false"})
    )

    dockerfile = Template.to_dockerfile(template)

    expected_dockerfile = """FROM ubuntu:24.04
ENV NODE_ENV=production PORT=8080
ENV DEBUG=false
"""
    assert dockerfile == expected_dockerfile


@pytest.mark.skip_debug()
def test_to_dockerfile_from_base_image():
    template = Template().from_base_image()

    dockerfile = Template.to_dockerfile(template)

    expected_dockerfile = """FROM e2bdev/base
"""
    assert dockerfile == expected_dockerfile

    # The generated FROM and the docstring must name the same image reference:
    # the docstring used to claim e2bdev/base:latest while builds started from
    # the untagged e2bdev/base.
    assert "(e2bdev/base)" in Template.from_base_image.__doc__
