import assert from "node:assert/strict";
import { describe, test } from "node:test";

import type { LogDetail } from "@/types/api";
// @ts-expect-error Node's TypeScript runner requires the explicit extension.
import { buildCurlCommand } from "./curl.ts";

function request(
  overrides: Partial<LogDetail["request"]> = {},
): LogDetail["request"] {
  return {
    method: "GET",
    url: "https://api.example.com/users",
    path: "/users",
    query: {},
    headers: {},
    uploadedFiles: [],
    body: {
      preview: "",
      size: 0,
      contentType: "",
      truncated: false,
      binary: false,
    },
    ...overrides,
  };
}

describe("buildCurlCommand", () => {
  test("formats a request without a body", () => {
    assert.deepEqual(
      buildCurlCommand(
        request({
          headers: {
            Accept: ["application/json", "text/plain"],
          },
        }),
      ),
      {
        command: [
          "curl --request GET",
          "  --url https://api.example.com/users",
          "  --header 'accept: application/json'",
          "  --header 'accept: text/plain'",
        ].join(" \\\n"),
        bodyOmitted: false,
      },
    );
  });

  test("splits a form-urlencoded body into data arguments", () => {
    const result = buildCurlCommand(
      request({
        method: "POST",
        url: "http://localhost:8080/proxy/rms-local/api/token",
        headers: {
          Authorization: ["Bearer {{Token}}"],
          "Content-Type": ["application/x-www-form-urlencoded"],
        },
        body: {
          preview:
            "UserName=Administrator&Password=Orion@1234&Grant_type=password",
          size: 73,
          contentType: "application/x-www-form-urlencoded; charset=utf-8",
          truncated: false,
          binary: false,
        },
      }),
    );

    assert.equal(
      result.command,
      [
        "curl --request POST",
        "  --url http://localhost:8080/proxy/rms-local/api/token",
        "  --header 'authorization: Bearer {{Token}}'",
        "  --header 'content-type: application/x-www-form-urlencoded'",
        "  --data UserName=Administrator",
        "  --data Password=Orion@1234",
        "  --data Grant_type=password",
      ].join(" \\\n"),
    );
    assert.equal(result.bodyOmitted, false);
  });

  test("quotes shell-sensitive URLs and text bodies", () => {
    const result = buildCurlCommand(
      request({
        method: "PATCH",
        url: "https://api.example.com/items?first=one&second=two words",
        body: {
          preview: "line one\nO'Reilly",
          size: 17,
          contentType: "application/json",
          truncated: false,
          binary: false,
        },
      }),
    );

    assert.ok(
      result.command.includes(
        "--url 'https://api.example.com/items?first=one&second=two words'",
      ),
    );
    assert.ok(result.command.includes("--data-raw 'line one\nO'\"'\"'Reilly'"));
  });

  for (const kind of ["binary", "truncated"] as const) {
    test(`omits an unavailable ${kind} body`, () => {
      const result = buildCurlCommand(
        request({
          method: "POST",
          body: {
            preview: kind === "truncated" ? "partial" : "",
            size: 2048,
            contentType: "application/octet-stream",
            truncated: kind === "truncated",
            binary: kind === "binary",
          },
        }),
      );

      assert.equal(result.bodyOmitted, true);
      assert.ok(!result.command.includes("--data"));
    });
  }
});
