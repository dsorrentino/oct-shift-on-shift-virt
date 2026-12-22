/**
 * What a nested cluster runs: OpenShift (the default, empty) or OKD, the
 * community distribution (no Red Hat pull secret needed). Mirrors the
 * orchestrator's release.Distribution.
 */
export type Distribution = '' | 'OKD';

export const isOKD = (d?: string): boolean => d === 'OKD';

/** "OpenShift" or "OKD", for labels such as "OKD 5.0". */
export const productName = (d?: string): string => (isOKD(d) ? 'OKD' : 'OpenShift');

/** What "Add virtualization" installs in a nested cluster of this distribution. */
export const virtProductName = (d?: string): string =>
  isOKD(d) ? 'KubeVirt (community HyperConverged)' : 'OpenShift Virtualization';

/**
 * The host's own distribution from its ClusterVersion ("5.0.0-okd-scos.10"
 * is OKD): new clusters default to it, so an OKD host does not start on a
 * choice that needs a Red Hat pull secret. Unknown (no permission to read
 * ClusterVersion, still loading) is OpenShift.
 */
export const hostDistribution = (version?: string): Distribution => (/okd/i.test(version || '') ? 'OKD' : '');
