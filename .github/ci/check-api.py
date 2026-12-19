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
    bulk = doc["paths"]["/ads/import"]["post"]
    body = bulk["requestBody"]["content"]["application/json"]
    schema = OAS30Validator(expand(doc, body["schema"]))
    item = {"title": "free"}
    schema.validate({"ads": [item] * 500})
    # A validator must let the API check for matching legacy receipts.
    for legacy in [None, {}]:
        schema.validate({"ads": [legacy]})
    for invalid in [[{"user_id": "x"}], [item] * 501,
                    [{"price_cents": 2**63}], [{"price_cents": -2**63 - 1}]]:
        if schema.is_valid({"ads": invalid}):
            raise ValueError("import schema accepted invalid input")
    print(f"Verified OpenAPI and {examples(doc, doc)} examples.")


if __name__ == "__main__":
    check(yaml.safe_load(SPEC.read_text()))
