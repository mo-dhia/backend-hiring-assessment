"""Check the examples clients copy and the wire constraints they depend on."""

from copy import deepcopy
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
            target = target[part.replace("~1", "/").replace("~0", "~")]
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
    delete = doc["paths"]["/ads/{adID}"]["delete"]
    if "requestBody" in delete:
        raise ValueError("unexpected DELETE request body")
    if set(delete["responses"]) != {"204", "400", "401", "404", "500", "503"}:
        raise ValueError("invalid DELETE response inventory")
    for status, response in expand(doc, delete["responses"]).items():
        headers = {name.lower() for name in response.get("headers", {})}
        if "content" in response:
            raise ValueError("unexpected DELETE response body")
        if ("retry-after" in headers) != (status == "503"):
            raise ValueError("unexpected DELETE retry advice")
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


def check_delete_controls(doc):
    # Each copy is valid OpenAPI but violates one part of the contract.
    for case, expected in (
        ("missing response", "invalid DELETE response inventory"),
        ("extra response", "invalid DELETE response inventory"),
        ("request body", "unexpected DELETE request body"),
        ("referenced body", "unexpected DELETE response body"),
        ("lowercase retry advice", "unexpected DELETE retry advice"),
    ):
        candidate = deepcopy(doc)
        delete = candidate["paths"]["/ads/{adID}"]["delete"]
        responses = delete["responses"]
        if case == "missing response":
            del responses["404"]
        elif case == "extra response":
            responses["202"] = {"description": "Accepted"}
        elif case == "request body":
            delete["requestBody"] = candidate["paths"]["/ads"]["post"]["requestBody"]
        elif case == "referenced body":
            candidate["components"].setdefault("responses", {})["BadInput"] = {
                "description": "Invalid input",
                "content": {"text/plain": {"schema": {"type": "string"}}},
            }
            responses["400"] = {"$ref": "#/components/responses/BadInput"}
        else:
            responses["500"] = {
                "description": "Server error",
                "headers": {"retry-after": {"schema": {"type": "integer"}}},
            }
        try:
            check(candidate)
        except ValueError as error:
            if str(error) != expected:
                raise
        else:
            raise ValueError(f"DELETE checker missed {case}")


if __name__ == "__main__":
    spec = yaml.safe_load(SPEC.read_text())
    check(spec)
    check_delete_controls(spec)
