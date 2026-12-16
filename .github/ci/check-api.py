"""Check the examples clients copy and the wire constraints they depend on."""

from pathlib import Path

import yaml
from openapi_schema_validator import OAS30Validator, oas30_format_checker
from openapi_spec_validator import validate

SPEC = Path("ads/internal/cmd/ads-api/specs/openapi.yaml")


def expand(doc, value):
    if isinstance(value, list):
        return [expand(doc, x) for x in value]
    if not isinstance(value, dict):
        return value
    if "$ref" in value:
        target = doc
        for part in value["$ref"].removeprefix("#/").split("/"):
            target = target[part]
        return expand(doc, target)
    return {key: expand(doc, child) for key, child in value.items()}


def examples(doc, value):
    if isinstance(value, list):
        return sum(examples(doc, x) for x in value)
    if not isinstance(value, dict):
        return 0
    count = 0
    if "example" in value:
        schema = expand(doc, value.get("schema", value))
        OAS30Validator(schema, format_checker=oas30_format_checker).validate(value["example"])
        count += 1
    return count + sum(examples(doc, child) for child in value.values())


def check(doc):
    validate(doc)
    paths = doc["paths"]
    head = paths["/ads/{adID}"]["head"]["responses"]
    if set(head) != {"200", "400", "404", "500"} or any("content" in r for r in head.values()):
        raise ValueError("invalid HEAD responses")
    manual = paths["/ads"]["post"]["responses"]
    if set(manual) != {"201", "400", "401", "408", "413", "429", "500", "503"}:
        raise ValueError("incomplete manual creation responses")
    for status, response in manual.items():
        if status != "201" and "content" in response:
            raise ValueError("unexpected manual error body")
        headers = response.get("headers", {})
        if status in {"429", "503"}:
            delay = headers["Retry-After"]
            if not delay["required"] or delay["schema"] != {"type": "integer", "format": "int64", "minimum": 1}:
                raise ValueError("invalid manual delay")
        elif "Retry-After" in headers:
            raise ValueError("unexpected manual retry advice")
    bulk = paths["/ads/import"]["post"]
    responses = bulk["responses"]
    if set(responses) != {"201", "400", "401", "408", "409", "413", "500", "503"}:
        raise ValueError("incomplete import responses")
    if any("content" in v for k, v in responses.items() if k != "201"):
        raise ValueError("unexpected import error body")
    retry = responses["503"]["headers"]["Retry-After"]
    if retry["schema"]["enum"] != [1]:
        raise ValueError("missing retry delay")
    key = OAS30Validator(bulk["parameters"][0]["schema"])
    if not key.is_valid("a-B_12.3") or any(key.is_valid(x) for x in ["", "a b", "x" * 129]):
        raise ValueError("invalid key limits")
    body = bulk["requestBody"]["content"]["application/json"]
    if "example" not in body or "example" not in responses["201"]["content"]["application/json"]:
        raise ValueError("missing import examples")
    schema = OAS30Validator(expand(doc, body["schema"]))
    for valid in [None, {}, {"ads": None}, {"ads": [None] * 500},
                  {"ads": [{"title": None, "price_cents": n} for n in (-2**63, 2**63 - 1)]}]:
        schema.validate(valid)
    for invalid in [{"owner": 1}, {"ads": [{}] * 501}, {"ads": [{"user_id": "x"}]},
                    *[{"ads": [{"price_cents": n}]} for n in ("1", 2**63, -2**63 - 1)]]:
        if schema.is_valid(invalid):
            raise ValueError("import schema accepted invalid input")
    print(f"Verified OpenAPI and {examples(doc, doc)} examples.")


if __name__ == "__main__":
    check(yaml.safe_load(SPEC.read_text()))
