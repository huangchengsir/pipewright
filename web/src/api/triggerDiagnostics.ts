import { http, type HttpOptions } from "./http";

export interface DeliveryRecord {
  event: string;
  branch: string;
  commit: string;
  outcome: string;
  createdAt: string;
  runId?: string;
}
export interface RuleResult {
  outcome: string;
  pattern?: string;
  pathCheck: "disabled" | "not_reached" | "match" | "miss" | "unavailable";
}
export function deliveries(id: string, page: number, options: HttpOptions) {
  return http.get<{ items: DeliveryRecord[]; more: boolean }>(
    "/api/projects/" +
      encodeURIComponent(id) +
      "/trigger/deliveries?page=" +
      page,
    options,
  );
}
export function simulatePush(
  id: string,
  branch: string,
  files: string[],
  options: HttpOptions,
) {
  return http.post<RuleResult>(
    "/api/projects/" + encodeURIComponent(id) + "/trigger/simulate",
    { branch, files },
    options,
  );
}
