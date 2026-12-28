import type { EnvironmentTimeline } from "../api/environments";

export function versionLabel(env: EnvironmentTimeline) {
  const current = env.active;
  if (!current) return "";
  const tag = current.branch?.match(/^refs\/tags\/(.+)$/);
  return tag?.[1] || current.commit?.slice(0, 7) || "";
}

export function attention(env: EnvironmentTimeline) {
  return (
    !!env.deployments[0] &&
    (!env.active || env.deployments[0].status !== "success")
  );
}

export function different(
  env: EnvironmentTimeline,
  baseline?: EnvironmentTimeline,
) {
  const left = env.active?.commit;
  const right = baseline?.active?.commit;
  return !!left && !!right && left !== right;
}
