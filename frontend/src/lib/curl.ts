import type { LogDetail } from "@/types/api";

export type CurlCommandResult = {
  command: string;
  bodyOmitted: boolean;
};

const SAFE_SHELL_ARGUMENT = /^[A-Za-z0-9_@%+=:,./-]+$/;

export function buildCurlCommand(
  request: LogDetail["request"],
): CurlCommandResult {
  const commandLines = [
    `curl --request ${quoteShellArgument(request.method.toUpperCase())}`,
    `  --url ${quoteShellArgument(request.url)}`,
  ];

  for (const [name, values] of Object.entries(request.headers)) {
    for (const value of values) {
      commandLines.push(
        `  --header ${quoteShellArgument(`${name.toLowerCase()}: ${value}`)}`,
      );
    }
  }

  const bodyOmitted =
    request.body.size > 0 && (request.body.binary || request.body.truncated);

  if (!bodyOmitted && request.body.preview) {
    if (isFormUrlEncoded(request.body.contentType)) {
      for (const field of request.body.preview.split("&")) {
        commandLines.push(`  --data ${quoteShellArgument(field)}`);
      }
    } else {
      commandLines.push(
        `  --data-raw ${quoteShellArgument(request.body.preview)}`,
      );
    }
  }

  return {
    command: commandLines.join(" \\\n"),
    bodyOmitted,
  };
}

function isFormUrlEncoded(contentType: string) {
  return (
    contentType.split(";", 1)[0].trim().toLowerCase() ===
    "application/x-www-form-urlencoded"
  );
}

function quoteShellArgument(value: string) {
  if (value && SAFE_SHELL_ARGUMENT.test(value)) {
    return value;
  }

  return `'${value.replaceAll("'", "'\"'\"'")}'`;
}
