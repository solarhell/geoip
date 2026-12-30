// Cloudflare Worker Cron trigger for GitHub Actions publish.yml.
// Keeps daily GeoIP database updates reliable even if the repository has no
// commits for 60+ days (which disables native GitHub Actions schedules).
export default {
  async scheduled(_event, env, ctx) {
    ctx.waitUntil(triggerPublish(env));
  },
};

async function triggerPublish(env) {
  const repo = env.GITHUB_REPO; // e.g. "solarhell/geoip"
  const workflow = env.GITHUB_WORKFLOW || "publish.yml";
  const ref = env.GITHUB_REF || "master";
  const url = `https://api.github.com/repos/${repo}/actions/workflows/${workflow}/dispatches`;

  const resp = await fetch(url, {
    method: "POST",
    headers: {
      Authorization: `Bearer ${env.GITHUB_TOKEN}`,
      Accept: "application/vnd.github+json",
      "User-Agent": "geoip-cron-worker",
      "Content-Type": "application/json",
    },
    body: JSON.stringify({ ref }),
  });

  if (!resp.ok) {
    const body = await resp.text();
    throw new Error(`GitHub dispatch failed (${resp.status}): ${body}`);
  }
}
