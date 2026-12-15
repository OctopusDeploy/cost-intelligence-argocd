# UI plugin checklist (ui/src)

The plugin runs inside Argo CD's page on Argo CD's React, so most review findings are about what Argo CD will break, not what the plugin's own build accepts.

## Hard constraints
- **React is not bundled.** Webpack maps React to `window.React`: 16.14 on Argo CD 3.4, 19 on 3.5. Flag `useSyncExternalStore`, `useId`, `useTransition`, `useDeferredValue`, `react-dom/client`, `createRoot`, `use()`, and any new dependency that imports them. ESLint is supposed to reject them: check the lint rule still covers a newly used API. `"jsx": "react"` stays in tsconfig.
- **No `.d.ts` in `src`** (`find src -name '*.d.ts'` must be empty).
- **Argo CD's CSS** removes outlines with `!important`, so inline focus styles do nothing. Never `outline: 'none'`. Global rules live in `src/theme/globalStyles.ts`, every rule scoped to `.cost-intel` (a test enforces it). Every root view sets `className={PLUGIN_CLASS}`, spreads `pluginRootStyle(t)`, calls `useGlobalStyles()`.
- **System-level registration** in `index.tsx` is deferred with `setTimeout(0)` on purpose; read the comment before touching it.

## Design system
- Colours only from `src/theme/tokens.ts` (`useTokens()`). A hex, `rgb(`, or named colour in a component is a finding. `cardStyle(t)` is the container; `series` the chart palette.
- Reuse before building: `TabBar`, `StatStrip`, `Notice`/`ErrorNotice`, `ReloadButton`, `MeasuredLabel`, `Share`, `AdviceCard`, `Chip`, `levelIcon`/`LEVEL_LABELS`, `icons.tsx`. A near-copy of one of these is a finding.
- Money and percent through `src/utils/format.ts`. A hand `toFixed` on a currency is a finding.
- Same concept, same words and icon on every page; columns beside a total add up to it.

## Behaviour
- Authorization headers: app calls send `headers(ctx)`, cluster calls send `clusterHeaders()`. A fetch without them gets 403 in production and passes in a mock.
- URL state through `useUrlState` (`costTab`, `costNs`, `costLabel`, `costScope`, `costRange`, `costFrom`, `costTo`). `push` for navigation, `replace` for refinements. Never read or write Argo CD's own query parameters.
- Filters apply without a submit button: text queries after a 400ms debounce, chips/selects/tabs immediately.
- Pages refresh every 30s without a spinner and keep the last good data on failure. Per-component timers are a finding: theme comes from the one shared poller (`useTheme`).
- Scope mixing again: the UI must not compare or add namespace-scope and application-scope figures (`scope` field).

## Complexity
- **A figure computed twice.** Every figure has one owner: the API, or a tested function in `src/utils/` (`forecastMonthEnd`, `changeSinceLastSync`, `summarizeDaily` are the precedent; deriving in the UI is allowed). A component that recomputes a total, projection, percentage or delta inline, beside the API field or the util that already owns it, is the finding. The two copies drift (rounding, scope, the measured period) and pages stop agreeing. Fix: call the owner; a genuinely new UI-side figure goes in `src/utils/` with a test, not in the component.
- **Copy-paste blocks** between views or tabs that differ only in a prop or a fetch URL: name the shared component or hook that would merge them. A near-copy of an existing component is already a finding under "Design system".
- **Re-implemented dependency code**: a hand-written date, number or currency formatter, debounce, or fetch wrapper where a library already in `ui/package.json` `dependencies` does it. Check the package list at the head commit before accepting the new helper, and cite the library function. A new dependency is not the fix if it imports a React API the host does not provide (see the React note above).
- **Long components**: a component or hook the diff grows past about 80 lines (count with a tool), usually fetching, state, formatting and layout together. Name the split (a data hook plus a presentational component), never just "too long".
- **Logic only reachable through timers**: formatting or filter logic inside the 30s refresh or a debounce, so its test needs fake timers to reach it. Extract it to `src/utils/` and test it as a plain function.

## Layout and accessibility
- Adapts to its own container width (`useContainerWidth`, thresholds in `src/utils/layout.ts`), not the window's. Tables scroll in their own wrapper below `minWidth`; nothing overflows the page horizontally.
- Clickable things are `<button>`/`<a>`, never `<span onClick>`. Toggles `aria-pressed`; disclosures `aria-expanded` + `aria-controls`. Tables are CSS grids with `role="table"/"row"/"columnheader"/"cell"`. Inputs have `<label htmlFor>`. Result changes announced via a visually hidden `role="status"`. Charts: keyboard-readable, y-axis from zero, resize with the container, table view offered.

## Tests
- Behaviour, not styling (except accessibility). jest-dom is not installed: `getAttribute` / `textContent`. jsdom has no `localStorage`: stub it. `vi.useFakeTimers()` before rendering anything with a timer; advance with `advanceTimersByTimeAsync`; `waitFor` hangs under fake timers. Width tests stub `getBoundingClientRect` and restore in `afterEach`.
- Apply the mutation check: break the behaviour, would the test fail?

## Definition of done
`npm run lint`, `typecheck`, `test`, `build` pass. The PR cannot show this; say if the diff gives you no reason to believe it (for example a new API missing from the lint rule).
