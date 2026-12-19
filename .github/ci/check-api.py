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


PUBLIC = (("/health", "get"), ("/ads", "get"), ("/ads/{adID}", "get"), ("/ads/{adID}", "head"))
WRITES = {
    ("/ads", "post"): ("manual", "ads:write", {"201", "400", "401", "403", "408", "413", "429", "500", "503"}),
    ("/ads/import", "post"): ("import", "ads:import", {"201", "400", "401", "403", "408", "409", "413", "500", "503"}),
    ("/ads/{adID}", "delete"): ("DELETE", "ads:write", {"204", "400", "401", "403", "404", "500", "503"}),
}
REALM = 'Bearer realm="ads-api"'


def check_contract(doc):
    paths = doc["paths"]
    if doc["info"]["version"] != "2.0.0":
        raise ValueError("unexpected API version")
    schemes = doc["components"]["securitySchemes"]
    if (set(schemes) != {"bearerAuth"} or schemes["bearerAuth"].get("type") != "http"
            or schemes["bearerAuth"].get("scheme") != "bearer"):
        raise ValueError("invalid bearer scheme")
    if doc.get("security") or any(paths[path][method].get("security") for path, method in PUBLIC):
        raise ValueError("reads require authentication")
    for (path, method), (action, scope, codes) in WRITES.items():
        op = paths[path][method]
        if op.get("security") != [{"bearerAuth": []}] or f"`{scope}`" not in op["description"]:
            raise ValueError(f"invalid {action} authorization")
        if method == "delete" and "requestBody" in op:
            raise ValueError("unexpected DELETE request body")
        if set(op["responses"]) != codes:
            raise ValueError(f"invalid {action} response inventory")
        challenges = {
            "400": [REALM + ', error="invalid_request"'],
            "401": [REALM, REALM + ', error="invalid_token"'],
            "403": [REALM + f', error="insufficient_scope", scope="{scope}"'],
        }
        for status, response in expand(doc, op["responses"]).items():
            if status != "201" and "content" in response:
                raise ValueError(f"unexpected {action} response body")
            fields = response.get("headers", {})
            headers = {name.lower(): value for name, value in fields.items()}
            if len(headers) != len(fields):
                raise ValueError(f"duplicate {action} header")
            if status in challenges:
                check_header(headers, "www-authenticate", status != "400",
                             {"type": "string", "enum": challenges[status]})
            elif "www-authenticate" in headers:
                raise ValueError(f"unexpected {action} challenge")
            if status in challenges or status == "503":
                required = status in ("401", "403")
                check_header(headers, "cache-control", required, {"type": "string", "enum": ["no-store"]})
            if status in ("429", "503"):
                delay = ({"type": "integer", "format": "int64", "minimum": 1}
                         if action == "manual" else {"type": "integer", "enum": [1]})
                check_header(headers, "retry-after", True, delay)
            elif "retry-after" in headers:
                raise ValueError(f"unexpected {action} retry advice")


def check_header(headers, name, required, schema):
    header = headers.get(name, {})
    if header.get("required", False) is not required or header.get("schema") != schema:
        raise ValueError(f"invalid {name} header")


def check(doc):
    validate(doc)
    check_contract(doc)
    paths = doc["paths"]
    head = paths["/ads/{adID}"]["head"]["responses"]
    if set(head) != {"200", "400", "404", "500"} or any("content" in r for r in head.values()):
        raise ValueError("invalid HEAD responses")
    bulk = paths["/ads/import"]["post"]
    responses = bulk["responses"]
    key = OAS30Validator(bulk["parameters"][0]["schema"])
    if not key.is_valid("a-B_12.3") or any(key.is_valid(x) for x in ["", "a b", "x" * 129]):
        raise ValueError("invalid key limits")
    body = bulk["requestBody"]["content"]["application/json"]
    if "example" not in body or "example" not in responses["201"]["content"]["application/json"]:
        raise ValueError("missing import examples")
    schema = OAS30Validator(expand(doc, body["schema"]))
    for valid in [None, {}, {"ads": None}, {"ads": [None] * 500},
                  {"ads": [{}]}, {"ads": [{"title": "free"}] * 500},
                  {"ads": [{"title": None, "price_cents": n} for n in (-2**63, 2**63 - 1)]}]:
        schema.validate(valid)
    for invalid in [{"owner": 1}, {"ads": [{}] * 501}, {"ads": [{"user_id": "x"}]},
                    *[{"ads": [{"price_cents": n}]} for n in ("1", 2**63, -2**63 - 1)]]:
        if schema.is_valid(invalid):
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


def check_auth_controls(doc):
    def reject(candidate, reason):
        try:
            check_contract(candidate)
        except ValueError as error:
            if str(error) != reason:
                raise
        else:
            raise ValueError(f"checker missed {reason}")

    candidate = deepcopy(doc)
    candidate["components"]["securitySchemes"]["bearerAuth"]["scheme"] = "basic"
    reject(candidate, "invalid bearer scheme")
    for target in (*PUBLIC, None):
        candidate = deepcopy(doc)
        op = candidate if target is None else candidate["paths"][target[0]][target[1]]
        op["security"] = [{"bearerAuth": []}]
        reject(candidate, "reads require authentication")
    for (path, method), (action, scope, _) in WRITES.items():
        for name in ("security", "description"):
            candidate = deepcopy(doc)
            op = candidate["paths"][path][method]
            op[name] = [] if name == "security" else op[name].replace(scope, "unrelated")
            reject(candidate, f"invalid {action} authorization")
        for code, name in (("400", "WWW-Authenticate"), ("400", "Cache-Control"),
                           ("401", "WWW-Authenticate"), ("401", "Cache-Control"),
                           ("403", "WWW-Authenticate"), ("403", "Cache-Control"),
                           ("503", "Cache-Control"), ("503", "Retry-After")):
            candidate = deepcopy(doc)
            responses = candidate["paths"][path][method]["responses"]
            response = responses[code] = expand(candidate, responses[code])
            header = response["headers"][name]
            header["required"] = not header.get("required", False)
            reject(candidate, f"invalid {name.lower()} header")
        candidate = deepcopy(doc)
        response = candidate["paths"][path][method]["responses"]["403"]
        response["headers"]["WWW-Authenticate"]["schema"]["enum"] = [REALM]
        reject(candidate, "invalid www-authenticate header")
        candidate = deepcopy(doc)
        responses = candidate["paths"][path][method]["responses"]
        response = responses["500"] = expand(candidate, responses["500"])
        response.setdefault("headers", {})["retry-after"] = {"schema": {"type": "integer"}}
        reject(candidate, f"unexpected {action} retry advice")
        candidate = deepcopy(doc)
        del candidate["paths"][path][method]["responses"]["403"]
        reject(candidate, f"invalid {action} response inventory")
        candidate = deepcopy(doc)
        response = candidate["paths"][path][method]["responses"]["503"]
        response["headers"]["Retry-After"]["schema"] = {"type": "integer", "enum": [2]}
        reject(candidate, "invalid retry-after header")


if __name__ == "__main__":
    spec = yaml.safe_load(SPEC.read_text())
    check(spec)
    check_delete_controls(spec)
    check_auth_controls(spec)
