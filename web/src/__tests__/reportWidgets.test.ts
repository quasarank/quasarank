import { describe, expect, it } from 'vitest';
import packageJson from '../../package.json';
import * as reportWidgets from '../report-widgets/index';
import reportWidgetsSource from '../report-widgets/index.ts?raw';

describe('report widgets bundle', () => {
  it('exposes only the version placeholder and no map API', () => {
    expect(Object.keys(reportWidgets).sort()).toEqual(['version']);
    expect(reportWidgets.version).toBe('0.1.0');
    expect('mountGeoGrid' in reportWidgets).toBe(false);
  });

  it('carries no Leaflet import or dependency', () => {
    expect(reportWidgetsSource).not.toMatch(/leaflet/i);
    const deps: Record<string, string> = {
      ...packageJson.dependencies,
      ...packageJson.devDependencies,
    };
    expect(Object.keys(deps).filter((name) => /leaflet/i.test(name))).toEqual([]);
  });
});
