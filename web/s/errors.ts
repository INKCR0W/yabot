import type { FieldError } from "../shared/api";

export type ErrorKind = "unauthorized" | "forbidden" | "invalid" | "message";

type ErrorResult = { status: number; code: string; fields?: Record<string, FieldError> };

export function errorKind({ status, code, fields }: ErrorResult): ErrorKind {
  if (status === 401) {
    return "unauthorized";
  }
  if (status === 403 && code === "forbidden") {
    return "forbidden";
  }
  if (status === 422 && code === "invalid" && fields && Object.keys(fields).length > 0) {
    return "invalid";
  }
  return "message";
}
