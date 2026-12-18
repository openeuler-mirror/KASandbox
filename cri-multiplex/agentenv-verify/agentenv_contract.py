"""AgentENV 与 E2B 内部 API 的共享请求契约检查。"""

SNAPSHOT_POSTS = {
    ("post", "/internal/sandboxes/{sandboxID}/pause-snapshot"),
    ("post", "/internal/sandboxes/{sandboxID}/snapshot-templates"),
}
DEFAULT_TEAM_QUERIES = {
    ("delete", "/internal/snapshot-templates/{snapshotID}"),
    ("get", "/internal/snapshots/{snapshotID}/resolve"),
    ("delete", "/internal/templates/{templateID}"),
}


def expand(document, value, *, normalize_nullable=False):
    if isinstance(value, list):
        return [expand(document, item, normalize_nullable=normalize_nullable) for item in value]
    if not isinstance(value, dict):
        return value
    if "$ref" in value:
        target = document
        for part in value["$ref"].split("/")[1:]:
            target = target[part.replace("~1", "/").replace("~0", "~")]
        return expand(document, target, normalize_nullable=normalize_nullable)
    result = {
        key: expand(document, item, normalize_nullable=normalize_nullable)
        for key, item in value.items()
        if key not in ("description", "summary", "example", "examples")
    }
    if normalize_nullable and result.pop("nullable", False) and "type" in result:
        result["type"] = [result["type"], "null"]
    return result


def check_user_fields(value, location="request"):
    if isinstance(value, list):
        for item in value:
            check_user_fields(item, location)
    elif isinstance(value, dict):
        for name in value.get("properties", {}):
            if name.lower().replace("_", "").replace("-", "") in {"user", "userid", "username"}:
                raise ValueError(f"不需要的用户字段: {location}.{name}")
        name = value.get("name", "")
        if value.get("in") and name.lower().replace("_", "").replace("-", "") in {"user", "userid", "username"}:
            raise ValueError(f"不需要的用户参数: {location}.{name}")
        for key, item in value.items():
            check_user_fields(item, f"{location}.{key}")


def snapshot_body_matches(agent_body, e2b_body):
    if not (agent_body and agent_body.get("required") is True
            and e2b_body and e2b_body.get("required") is True):
        return False
    agent_schema = agent_body.get("content", {}).get("application/json", {}).get("schema", {})
    e2b_schema = e2b_body.get("content", {}).get("application/json", {}).get("schema", {})
    fields = {"operation_id", "team_id"}
    e2b_properties = e2b_schema.get("properties", {})
    return (
        set(agent_schema.get("required", ())) == fields
        and fields <= set(e2b_schema.get("required", ()))
        and fields <= e2b_properties.keys()
        and agent_schema.get("type") == "object"
        and agent_schema.get("additionalProperties", True) is True
        and agent_schema.get("properties") == {field: e2b_properties[field] for field in fields}
    )


def validate_request(agent, kas, method, path, operation, other, legacy=False):
    location = f"{method} {path}"
    agent_parameters = expand(agent, operation.get("parameters"))
    e2b_parameters = expand(kas, other.get("parameters"))
    agent_body = expand(agent, operation.get("requestBody"))
    e2b_body = expand(kas, other.get("requestBody"))
    check_user_fields(agent_parameters, location)
    check_user_fields(agent_body, location)

    if not legacy and (method, path) in DEFAULT_TEAM_QUERIES:
        # AgentENV 可用默认团队查询，E2B 仍要求明确传入 team_id。
        agent_team = next((param for param in agent_parameters or [] if param.get("name") == "team_id"), {})
        e2b_team = next((param for param in e2b_parameters or [] if param.get("name") == "team_id"), {})
        if (agent_team.get("in") != "query" or agent_team.get("required") is not False
                or e2b_team.get("in") != "query" or e2b_team.get("required") is not True):
            raise ValueError(f"请求契约不一致: {location} parameters")
        agent_team["required"] = True
    if agent_parameters != e2b_parameters:
        raise ValueError(f"请求契约不一致: {location} parameters")

    if not legacy and (method, path) in SNAPSHOT_POSTS:
        # AgentENV 从运行中的 Sandbox 读取快照元数据。
        if [(param.get("name"), param.get("in"), param.get("required")) for param in agent_parameters or []] != [
            ("sandboxID", "path", True),
        ]:
            raise ValueError(f"请求契约不一致: {location} parameters")
        if not snapshot_body_matches(agent_body, e2b_body):
            raise ValueError(f"请求契约不一致: {location} requestBody")
    elif agent_body != e2b_body:
        raise ValueError(f"请求契约不一致: {location} requestBody")
