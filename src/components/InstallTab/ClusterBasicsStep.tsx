import React, { FC, useEffect, useMemo, useState } from 'react';
import { useTranslation } from 'react-i18next';
import {
  Button,
  Form,
  FormGroup,
  FormHelperText,
  FormSelect,
  FormSelectOption,
  HelperText,
  HelperTextItem,
  InputGroup,
  InputGroupItem,
  Radio,
  Spinner,
  TextInput,
} from '@patternfly/react-core';
import { PlusCircleIcon } from '@patternfly/react-icons';
import { K8sResourceCommon, useK8sWatchResource } from '@openshift-console/dynamic-plugin-sdk';
import { ClusterConfig } from './types';
import {
  validateClusterName,
  validateDomain,
  validateNamespace,
} from '../../utils/validation';
import { fetchOCPVersions } from '../../utils/api';
import { isOKD, productName } from '../../utils/distribution';

const I18N = 'plugin__oct-shift-on-shift-virt';

// Same as the orchestrator's release.SupportedMinors (used if the API is unreachable).
const FALLBACK_VERSIONS = ['5.0', '4.22'];

type NamespaceKind = K8sResourceCommon & {
  metadata: { name: string; labels?: Record<string, string> };
};

interface Props {
  config: ClusterConfig;
  onChange: (patch: Partial<ClusterConfig>) => void;
}

const ClusterBasicsStep: FC<Props> = ({ config, onChange }) => {
  const { t } = useTranslation(I18N);
  const [ocpVersions, setOcpVersions] = useState<string[]>(FALLBACK_VERSIONS);
  // Release each version installs today ("4.22" -> "4.22.22"), when the
  // orchestrator could reach the OpenShift update graph.
  const [latestReleases, setLatestReleases] = useState<Record<string, string>>({});
  const [versionsLoading, setVersionsLoading] = useState(true);
  const [createNewNs, setCreateNewNs] = useState(false);
  const [nsFilter, setNsFilter] = useState('');

  const [allNamespaces, nsLoaded] = useK8sWatchResource<NamespaceKind[]>({
    groupVersionKind: { version: 'v1', kind: 'Namespace' },
    isList: true,
  });

  const nsList = useMemo(() => {
    const items = Array.isArray(allNamespaces) ? allNamespaces : [];
    const filtered = items.filter(
      (ns) => ns.metadata?.labels?.['k8s.ovn.org/primary-user-defined-network'] !== undefined,
    );
    const names = filtered.map((ns) => ns.metadata?.name || '').filter(Boolean).sort();
    if (!nsFilter) return names;
    return names.filter((n) => n.includes(nsFilter.toLowerCase()));
  }, [allNamespaces, nsFilter]);

  // The versions offered depend on the distribution (OKD releases come from
  // quay.io/okd/scos-release); refetch when it changes.
  useEffect(() => {
    // A slower answer for the previous distribution must not overwrite this one.
    let current = true;
    setVersionsLoading(true);
    setLatestReleases({});
    fetchOCPVersions(config.distribution || undefined)
      .then((data: unknown) => {
        if (!current) return;
        const resp = data as { items?: string[]; latest?: Record<string, string> };
        setOcpVersions(resp.items?.length ? resp.items : FALLBACK_VERSIONS);
        if (resp.latest) setLatestReleases(resp.latest);
      })
      .catch(() => current && setOcpVersions(FALLBACK_VERSIONS))
      .finally(() => current && setVersionsLoading(false));
    return () => {
      current = false;
    };
  }, [config.distribution]);
  const product = productName(config.distribution);

  const nameError = config.clusterName ? validateClusterName(config.clusterName) : undefined;
  const domainError = config.baseDomain ? validateDomain(config.baseDomain) : undefined;
  const nsError = config.namespace ? validateNamespace(config.namespace) : undefined;

  return (
    <Form className="sos-form">
      <FormGroup label={t('Cluster Name')} isRequired fieldId="cluster-name">
        <TextInput
          id="cluster-name"
          value={config.clusterName}
          onChange={(_e, val) => {
            const patch: Partial<ClusterConfig> = { clusterName: val };
            if (!config.namespace || config.namespace === `${config.clusterName}-ns`) {
              patch.namespace = `${val}-ns`;
            }
            onChange(patch);
          }}
          validated={nameError ? 'error' : 'default'}
          placeholder="my-cluster"
        />
        <FormHelperText>
          <HelperText>
            <HelperTextItem variant={nameError ? 'error' : 'default'}>
              {nameError || t('Enter a DNS-safe cluster name (lowercase, alphanumeric, hyphens)')}
            </HelperTextItem>
          </HelperText>
        </FormHelperText>
      </FormGroup>

      <FormGroup label={t('Base Domain')} isRequired fieldId="base-domain">
        <TextInput
          id="base-domain"
          value={config.baseDomain}
          onChange={(_e, val) => onChange({ baseDomain: val })}
          validated={domainError ? 'error' : 'default'}
          placeholder="example.com"
        />
        <FormHelperText>
          <HelperText>
            <HelperTextItem variant={domainError ? 'error' : 'default'}>
              {domainError || t('Enter the base domain (e.g. example.com)')}
            </HelperTextItem>
          </HelperText>
        </FormHelperText>
      </FormGroup>

      <FormGroup label={t('Namespace')} isRequired fieldId="namespace">
        {!nsLoaded ? <Spinner size="md" /> : createNewNs ? (
          <>
            <InputGroup>
              <InputGroupItem isFill>
                <TextInput
                  id="namespace"
                  value={config.namespace}
                  onChange={(_e, val) => onChange({ namespace: val })}
                  validated={nsError ? 'error' : 'default'}
                  placeholder="my-cluster-ns"
                />
              </InputGroupItem>
              <InputGroupItem>
                <Button variant="link" onClick={() => setCreateNewNs(false)}>
                  {t('Use existing')}
                </Button>
              </InputGroupItem>
            </InputGroup>
            <FormHelperText>
              <HelperText>
                <HelperTextItem variant={nsError ? 'error' : 'default'}>
                  {nsError || t('Enter a name for the new namespace (will be created during deployment)')}
                </HelperTextItem>
              </HelperText>
            </FormHelperText>
          </>
        ) : (
          <>
            <FormHelperText>
              <HelperText>
                <HelperTextItem>
                  {t('Only namespaces with primary user-defined network support are shown.')}
                </HelperTextItem>
              </HelperText>
            </FormHelperText>
            <TextInput
              id="namespace-filter"
              value={nsFilter}
              onChange={(_e, val) => setNsFilter(val)}
              placeholder={t('Type to filter namespaces...')}
              style={{ marginBottom: '4px' }}
            />
            <InputGroup>
              <InputGroupItem isFill>
                <FormSelect
                  id="namespace"
                  value={config.namespace}
                  onChange={(_e, val) => onChange({ namespace: val })}
                >
                  <FormSelectOption key="" value="" label={t('Select a namespace')} isDisabled />
                  {nsList.map((ns) => (
                    <FormSelectOption key={ns} value={ns} label={ns} />
                  ))}
                </FormSelect>
              </InputGroupItem>
              <InputGroupItem>
                <Button
                  variant="link"
                  icon={<PlusCircleIcon />}
                  onClick={() => {
                    setCreateNewNs(true);
                    onChange({ namespace: `${config.clusterName || 'cluster'}-ns` });
                  }}
                >
                  {t('Create new')}
                </Button>
              </InputGroupItem>
            </InputGroup>
          </>
        )}
      </FormGroup>

      <FormGroup label={t('Distribution')} isRequired fieldId="distribution" role="radiogroup" isInline>
        <Radio
          id="distribution-openshift"
          name="distribution"
          label={t('OpenShift')}
          isChecked={!isOKD(config.distribution)}
          onChange={() => onChange({ distribution: '', ocpVersion: '' })}
        />
        <Radio
          id="distribution-okd"
          name="distribution"
          label={t('OKD (community distribution)')}
          isChecked={isOKD(config.distribution)}
          onChange={() => onChange({ distribution: 'OKD', ocpVersion: '' })}
        />
        <FormHelperText>
          <HelperText>
            <HelperTextItem>
              {isOKD(config.distribution)
                ? t('OKD is the community distribution of OpenShift. It needs no Red Hat pull secret; nested virtualization uses the community KubeVirt operator.')
                : t('Red Hat OpenShift. Needs a Red Hat pull secret.')}
            </HelperTextItem>
          </HelperText>
        </FormHelperText>
      </FormGroup>

      <FormGroup label={t('{{product}} Version', { product })} isRequired fieldId="ocp-version">
        {versionsLoading ? <Spinner size="md" /> : (
          <FormSelect
            id="ocp-version"
            value={config.ocpVersion}
            onChange={(_e, val) => onChange({ ocpVersion: val })}
          >
            <FormSelectOption key="" value="" label={t('Select the {{product}} version to deploy', { product })} isDisabled />
            {ocpVersions.map((v) => (
              <FormSelectOption
                key={v}
                value={v}
                label={
                  latestReleases[v]
                    ? t('{{product}} {{version}} (currently {{release}})', { product, version: v, release: latestReleases[v] })
                    : `${product} ${v}`
                }
              />
            ))}
          </FormSelect>
        )}
        <FormHelperText>
          <HelperText>
            <HelperTextItem>
              {t('Installs the newest release of the selected version available when the installation starts.')}
            </HelperTextItem>
          </HelperText>
        </FormHelperText>
      </FormGroup>
    </Form>
  );
};

export default ClusterBasicsStep;
