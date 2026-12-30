import { prepareRuntime } from './prepare.mjs';

export default async function globalSetup() {
  // When E2E_RUNTIME_PATH points at an externally prepared runtime (e.g. an
  // isolated temporary archive of a specific commit), skip the default
  // preparation so the user's .e2e work directory and any previously
  // installed binary are never touched.
  if (process.env.E2E_RUNTIME_PATH) return;
  await prepareRuntime();
}
