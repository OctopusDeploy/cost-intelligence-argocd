import React from 'react';
import { ErrorIcon, WarningIcon } from './icons';
import { Callout } from './Notice';
import { useTokens } from '../theme/tokens';
import { CostAnomaly } from '../utils/api';
import { formatMoney } from '../utils/format';

// AnomalyNotice reports a cost that departs from the rolling average of recent syncs. The summary is
// built here rather than taken from the API's message, which formats the average without grouping.
export const AnomalyNotice: React.FC<{ anomaly: CostAnomaly }> = ({ anomaly }) => {
  const t = useTokens();
  const alert = anomaly.severity === 'alert';
  const average = `${formatMoney(anomaly.rollingAvg)}/mo`;

  return (
    <Callout
      icon={alert ? <ErrorIcon color={t.danger} /> : <WarningIcon color={t.warning} size={16} />}
      title={alert ? 'Cost alert' : 'Cost warning'}
      note={<>Rolling average over the last {anomaly.recordCount} syncs: {average}</>}
    >
      Cost is {Math.round(anomaly.score * 100)}% above the {anomaly.recordCount}-record average ({average})
    </Callout>
  );
};
