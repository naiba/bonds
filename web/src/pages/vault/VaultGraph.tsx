import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import { useParams, useNavigate } from "react-router-dom";
import {
  Card,
  ConfigProvider,
  Typography,
  Button,
  Select,
  Space,
  Tag,
  Tooltip,
  theme,
} from "antd";
import {
  ArrowLeftOutlined,
  FullscreenExitOutlined,
  FullscreenOutlined,
  ShareAltOutlined,
} from "@ant-design/icons";
import { useQuery } from "@tanstack/react-query";
import { useTranslation } from "react-i18next";
import { httpClient } from "@/api";
import NetworkGraph from "@/components/NetworkGraph";
import {
  vaultGraphQueryKey,
  vaultGraphURL,
} from "@/components/networkGraphQueryKey";
import type { VaultGraphFilters } from "@/components/networkGraphQueryKey";

const { Title, Text } = Typography;

// A force layout stops being readable long before it stops being renderable,
// so the default is a legibility choice. On a large vault it can leave most of
// the related contacts out, which is the reader's call to overrule, not ours.
const NODE_LIMITS = [400, 1000, 2500, 5000];
const DEFAULT_NODE_LIMIT = 1000;

const MIN_CANVAS_HEIGHT = 420;

interface VaultGraphFacetValue {
  value: string;
  label: string;
  count: number;
}

interface VaultGraphFacet {
  key: string;
  values: VaultGraphFacetValue[];
}

interface VaultGraphSummary {
  nodes?: { id: string }[];
  components?: number;
  isolated_contacts?: number;
  external_relationships?: number;
  truncated?: boolean;
  facets?: VaultGraphFacet[];
  filtered_out?: number;
}

export default function VaultGraph() {
  const { id } = useParams<{ id: string }>();
  const vaultId = id!;
  const navigate = useNavigate();
  const { t } = useTranslation();
  const { token } = theme.useToken();
  const [limit, setLimit] = useState(DEFAULT_NODE_LIMIT);
  const [filters, setFilters] = useState<VaultGraphFilters>({});
  const cardRef = useRef<HTMLDivElement>(null);
  const canvasRef = useRef<HTMLDivElement>(null);
  const [canvasHeight, setCanvasHeight] = useState(620);
  const [isFullscreen, setIsFullscreen] = useState(false);
  // iPhone Safari has no Element.requestFullscreen: offer no button there.
  const [canFullscreen] = useState(() => document.fullscreenEnabled === true);

  // Same query key as the canvas below, so the page and the drawing share one
  // request rather than each fetching the vault graph separately.
  const { data: summary } = useQuery({
    queryKey: vaultGraphQueryKey(vaultId, limit, filters),
    queryFn: async () => {
      const res = await httpClient.instance.get<{
        success: boolean;
        data: VaultGraphSummary;
      }>(vaultGraphURL(vaultId, limit, filters));
      return (res.data?.data ?? res.data) as VaultGraphSummary;
    },
  });

  const drawnContacts = summary?.nodes?.length ?? 0;
  const isolatedContacts = summary?.isolated_contacts ?? 0;
  const externalRelationships = summary?.external_relationships ?? 0;
  const filteredOut = summary?.filtered_out ?? 0;

  // The server omits facets nothing carries, so this renders a control only
  // where there is something to pick. On a vault where nobody has a gender set,
  // no gender control appears — and one appears by itself once they do.
  const facets = useMemo(() => summary?.facets ?? [], [summary?.facets]);
  const hasSelection = Object.values(filters).some(
    (values) => values.length > 0,
  );

  const selectFacet = (key: string, values: string[]) =>
    setFilters((current) => ({ ...current, [key]: values }));

  // The canvas takes the height the viewport has left once everything above
  // and below it is in view, so the graph fills the screen without the page
  // scrolling. In full screen the card itself is the scrolling box.
  const measureCanvas = useCallback(() => {
    const canvas = canvasRef.current;
    const card = cardRef.current;
    if (!canvas || !card) return;
    const fullscreen = document.fullscreenElement === card;
    const scroller = fullscreen ? card : document.documentElement;
    // Positions are taken in the scroller's content, whatever its scroll offset.
    const origin = fullscreen
      ? card.getBoundingClientRect().top - card.scrollTop
      : document.documentElement.getBoundingClientRect().top;
    const canvasBox = canvas.getBoundingClientRect();

    // The content under the canvas (count tags, paddings, the app footer) has a
    // fixed height, but a min-height layout pads it with empty space whenever
    // the page is shorter than the viewport. A fixed allowance for it left the
    // page scrolling; measure it with the page forced taller than the viewport.
    const spacer = scroller.clientHeight;
    const previousMargin = canvas.style.marginBottom;
    canvas.style.marginBottom = `${spacer}px`;
    const below = Math.max(
      0,
      scroller.scrollHeight -
        (canvas.getBoundingClientRect().bottom - origin) -
        spacer,
    );
    canvas.style.marginBottom = previousMargin;

    const top = canvasBox.top - origin;
    setCanvasHeight((current) => {
      // The graph's own legend sits inside the canvas wrapper, under the SVG.
      const legend = Math.max(0, canvasBox.height - current);
      const next = Math.max(
        MIN_CANVAS_HEIGHT,
        Math.floor(scroller.clientHeight - top - legend - below),
      );
      return Math.abs(current - next) > 4 ? next : current;
    });
  }, []);

  // The graph data decides whether the canvas or a placeholder is shown and how
  // many count tags wrap below it, so it is measured again once it arrives.
  useLayoutEffect(() => {
    measureCanvas();
  }, [measureCanvas, isFullscreen, facets.length, hasSelection, summary]);

  useEffect(() => {
    let timer: ReturnType<typeof setTimeout> | undefined;
    const onResize = () => {
      clearTimeout(timer);
      timer = setTimeout(measureCanvas, 150);
    };
    const onFullscreenChange = () => {
      setIsFullscreen(document.fullscreenElement === cardRef.current);
    };
    window.addEventListener("resize", onResize);
    document.addEventListener("fullscreenchange", onFullscreenChange);
    return () => {
      clearTimeout(timer);
      window.removeEventListener("resize", onResize);
      document.removeEventListener("fullscreenchange", onFullscreenChange);
    };
  }, [measureCanvas]);

  const toggleFullscreen = () => {
    const request = document.fullscreenElement
      ? document.exitFullscreen()
      : cardRef.current?.requestFullscreen();
    // The browser may refuse (permissions policy, no user activation). An
    // unhandled refusal was an uncaught error; the state follows the browser.
    request?.catch(() =>
      setIsFullscreen(document.fullscreenElement === cardRef.current),
    );
  };

  // Only the full screen element is painted. Popups portalled to document.body
  // (filter dropdowns, the limit selector, tooltips) were invisible there.
  const getFullscreenPopupContainer = useCallback(
    () => cardRef.current ?? document.body,
    [],
  );

  return (
    <div style={{ width: "100%", paddingBottom: 16 }}>
      <div
        style={{
          display: "flex",
          alignItems: "center",
          gap: 8,
          marginBottom: 8,
        }}
      >
        <Button
          type="text"
          icon={<ArrowLeftOutlined />}
          onClick={() => navigate(`/vaults/${vaultId}`)}
          style={{ color: token.colorTextSecondary }}
        />
        <ShareAltOutlined style={{ fontSize: 20, color: token.colorPrimary }} />
        <Title level={4} style={{ margin: 0 }}>
          {t("vault.graph.title")}
        </Title>
      </div>
      <Text type="secondary" style={{ display: "block", marginBottom: 20 }}>
        {t("vault.graph.description")}
      </Text>

      <div
        ref={cardRef}
        style={
          isFullscreen
            ? {
                background: token.colorBgLayout,
                padding: 16,
                overflow: "auto",
              }
            : undefined
        }
      >
        <ConfigProvider
          getPopupContainer={
            isFullscreen ? getFullscreenPopupContainer : undefined
          }
        >
          <Card styles={{ body: { paddingTop: 12 } }}>
            <div
              style={{
                display: "flex",
                flexWrap: "wrap",
                justifyContent: "space-between",
                alignItems: "center",
                gap: 8,
                marginBottom: 12,
              }}
            >
              <Space size={[8, 8]} wrap>
                {facets.map((facet) => (
                  <Select
                    key={facet.key}
                    mode="multiple"
                    allowClear
                    size="small"
                    maxTagCount="responsive"
                    // Responsive tags must measure against a stable width: an
                    // auto-sized Select can oscillate between a tag and "+1".
                    style={{ width: 220, maxWidth: "100%" }}
                    value={[...(filters[facet.key] ?? [])]}
                    onChange={(values: string[]) =>
                      selectFacet(facet.key, values)
                    }
                    placeholder={t(`vault.graph.facet.${facet.key}`)}
                    aria-label={t(`vault.graph.facet.${facet.key}`)}
                    options={facet.values.map((value) => ({
                      value: value.value,
                      label: `${value.label} (${value.count})`,
                    }))}
                  />
                ))}
                {hasSelection && (
                  <Button
                    size="small"
                    type="link"
                    onClick={() => setFilters({})}
                  >
                    {t("vault.graph.clearFilters")}
                  </Button>
                )}
              </Space>

              <Space size={8}>
                <Text type="secondary" style={{ fontSize: 12 }}>
                  {t("vault.graph.limitLabel")}
                </Text>
                <Select
                  size="small"
                  value={limit}
                  onChange={setLimit}
                  style={{ width: 110 }}
                  aria-label={t("vault.graph.limitLabel")}
                  options={NODE_LIMITS.map((value) => ({
                    value,
                    label: t("vault.graph.limitOption", { count: value }),
                  }))}
                />
                {canFullscreen && (
                  <Tooltip
                    title={t(
                      isFullscreen
                        ? "vault.graph.exitFullscreen"
                        : "vault.graph.fullscreen",
                    )}
                  >
                    <Button
                      size="small"
                      icon={
                        isFullscreen ? (
                          <FullscreenExitOutlined />
                        ) : (
                          <FullscreenOutlined />
                        )
                      }
                      onClick={toggleFullscreen}
                      aria-label={t(
                        isFullscreen
                          ? "vault.graph.exitFullscreen"
                          : "vault.graph.fullscreen",
                      )}
                    />
                  </Tooltip>
                )}
              </Space>
            </div>

            <div ref={canvasRef}>
              <NetworkGraph
                vaultId={vaultId}
                limit={limit}
                filters={filters}
                height={canvasHeight}
                emptyDescription={t(
                  hasSelection
                    ? "vault.graph.emptyFiltered"
                    : "vault.graph.empty",
                )}
              />
            </div>

            {/* What is not on the canvas matters as much as what is, so the counts
            that were left out are stated rather than silently dropped. */}
            <Space size={[8, 8]} wrap style={{ marginTop: 4 }}>
              <Tag color="blue">
                {t("vault.graph.drawn", { count: drawnContacts })}
              </Tag>
              {(summary?.components ?? 0) > 1 && (
                <Tag>
                  {t("vault.graph.clusters", {
                    count: summary?.components ?? 0,
                  })}
                </Tag>
              )}
              {filteredOut > 0 && (
                <Tag color="purple">
                  {t("vault.graph.filteredOut", { count: filteredOut })}
                </Tag>
              )}
              {isolatedContacts > 0 && (
                <Tag>
                  {t("vault.graph.isolated", { count: isolatedContacts })}
                </Tag>
              )}
              {externalRelationships > 0 && (
                <Tag>
                  {t("vault.graph.external", { count: externalRelationships })}
                </Tag>
              )}
              {summary?.truncated && (
                <Tag color="orange">{t("vault.graph.truncated")}</Tag>
              )}
            </Space>
          </Card>
        </ConfigProvider>
      </div>
    </div>
  );
}
