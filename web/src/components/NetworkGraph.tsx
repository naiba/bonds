import {
  useRef,
  useEffect,
  useLayoutEffect,
  useState,
  useCallback,
} from "react";
import * as d3 from "d3";
import { Spin, Empty, Typography, theme } from "antd";
import { useNavigate } from "react-router-dom";
import { useTranslation } from "react-i18next";
import { useQuery } from "@tanstack/react-query";
import { httpClient } from "@/api";
import type { ContactGraphRelation } from "@/api";
import {
  networkGraphQueryKey,
  vaultGraphQueryKey,
  vaultGraphURL,
} from "@/components/networkGraphQueryKey";
import type { VaultGraphFilters } from "@/components/networkGraphQueryKey";
import { graphEdgeLabelForNode } from "@/components/networkGraphRelations";
import { useElementWidth } from "@/hooks/useElementWidth";

const { Text } = Typography;

interface GraphNode extends d3.SimulationNodeDatum {
  id: string;
  label: string;
  is_center: boolean;
}

interface GraphEdge {
  source: string | GraphNode;
  target: string | GraphNode;
  type: string;
  inferred: boolean;
  relations?: ContactGraphRelation[];
}

interface GraphData {
  nodes: GraphNode[];
  edges: GraphEdge[];
}

interface KinshipResult {
  degree: number;
  path: string[];
}

interface NetworkGraphProps {
  vaultId: string;
  /** Omit to draw the whole vault instead of one contact's component. */
  contactId?: string;
  /** Vault mode only: maximum nodes to draw. 0 leaves it to the server. */
  limit?: number;
  /** Vault mode only: facet selections narrowing which contacts are drawn. */
  filters?: VaultGraphFilters;
  height?: number;
  emptyDescription?: string;
}

export default function NetworkGraph(props: NetworkGraphProps) {
  const identity = props.contactId
    ? networkGraphQueryKey({
        vaultId: props.vaultId,
        contactId: props.contactId,
      })
    : vaultGraphQueryKey(props.vaultId, props.limit, props.filters);

  // A different query represents a different canvas. Remounting prevents
  // selected contacts and a completed kinship calculation from leaking into a
  // filtered or differently-truncated graph, while TanStack Query still reuses
  // the cached response for this identity.
  return <NetworkGraphCanvas key={JSON.stringify(identity)} {...props} />;
}

function NetworkGraphCanvas({
  vaultId,
  contactId,
  limit = 0,
  filters,
  height = 500,
  emptyDescription,
}: NetworkGraphProps) {
  const svgRef = useRef<SVGSVGElement>(null);
  const {
    ref: containerRef,
    nodeRef: containerNodeRef,
    width: containerWidth,
  } = useElementWidth();
  // The drawing reads the canvas size when it is built; later size changes go
  // through resizeViewportRef so they never rebuild it (see the resize effect).
  const heightRef = useRef(height);
  const resizeViewportRef = useRef<
    ((width: number, height: number) => void) | null
  >(null);
  const [selectedNodes, setSelectedNodes] = useState<string[]>([]);
  const [kinship, setKinship] = useState<KinshipResult | null>(null);
  const [kinshipLoading, setKinshipLoading] = useState(false);
  const { token } = theme.useToken();
  const navigate = useNavigate();
  const { t } = useTranslation();

  const {
    data: graphData,
    isLoading: loading,
    isError: error,
  } = useQuery({
    queryKey: contactId
      ? networkGraphQueryKey({ vaultId, contactId })
      : vaultGraphQueryKey(vaultId, limit, filters),
    queryFn: async () => {
      const res = await httpClient.instance.get<{
        success: boolean;
        data: GraphData;
      }>(
        contactId
          ? `/vaults/${vaultId}/contacts/${contactId}/relationships/graph`
          : vaultGraphURL(vaultId, limit, filters),
      );
      const data = res.data?.data ?? res.data;
      if (data && "nodes" in data && "edges" in data) {
        return data;
      }
      return { nodes: [], edges: [] } as GraphData;
    },
  });

  const fetchKinship = useCallback(
    (nodeIds: string[]) => {
      if (nodeIds.length !== 2) {
        setKinship(null);
        return;
      }

      setKinshipLoading(true);

      httpClient.instance
        .get<{ success: boolean; data: KinshipResult }>(
          `/vaults/${vaultId}/contacts/${nodeIds[0]}/relationships/kinship/${nodeIds[1]}`,
        )
        .then((res) => {
          const data = res.data?.data ?? res.data;
          if (data && typeof data.degree === "number") {
            setKinship(data);
          } else {
            setKinship(null);
          }
        })
        .catch(() => {
          setKinship(null);
        })
        .finally(() => {
          setKinshipLoading(false);
        });
    },
    [vaultId],
  );

  const getNodeId = useCallback((node: string | GraphNode): string => {
    return typeof node === "string" ? node : node.id;
  }, []);

  useLayoutEffect(() => {
    heightRef.current = height;
  }, [height]);

  useEffect(() => {
    if (!graphData || !svgRef.current || !containerNodeRef.current) return;
    if (!graphData.nodes?.length) return;

    // Read the size from the DOM rather than from state: the measured width
    // arrives one render after the canvas mounts, and the page sizes the height
    // after its first layout. Depending on either redrew the whole graph (and
    // restarted the force layout) right after the first drawing.
    let width = containerNodeRef.current.clientWidth;
    let canvasHeight = heightRef.current;
    const isMobile = width < 600;

    const svg = d3.select(svgRef.current);
    svg.selectAll("*").remove();
    svg.attr("viewBox", `0 0 ${width} ${canvasHeight}`);

    const textColor = token.colorText;
    const edgeColor = token.colorBorder;
    const centerColor = token.colorPrimary;
    const nodeColor = token.colorTextTertiary;
    const hoverEdgeColor = token.colorInfo;

    const nodeRadius = isMobile ? 6 : 8;
    const centerNodeRadius = isMobile ? 9 : 12;
    const chargeStrength = isMobile ? -200 : -400;
    const linkDistance = isMobile ? 80 : 120;

    // 防御性处理：API 可能返回 nodes/edges 为 null 的情况
    const nodes: GraphNode[] = (graphData.nodes ?? []).map((n) => ({ ...n }));
    const edges: GraphEdge[] = (graphData.edges ?? []).map((e) => ({ ...e }));

    const g = svg.append("g");

    let userMovedView = false;
    const zoom = d3
      .zoom<SVGSVGElement, unknown>()
      .scaleExtent([0.05, 4])
      .on("zoom", (event: d3.D3ZoomEvent<SVGSVGElement, unknown>) => {
        // A sourceEvent means the reader zoomed or panned by hand: from then
        // on the canvas is theirs and the auto-fit below leaves it alone.
        if (event.sourceEvent) userMovedView = true;
        g.attr("transform", event.transform.toString());
      });
    svg.call(zoom).on("dblclick.zoom", null);

    svg.on("click", (event: MouseEvent) => {
      if (event.target === svgRef.current) {
        setSelectedNodes([]);
        fetchKinship([]);
      }
    });

    const link = g
      .append("g")
      .selectAll<SVGLineElement, GraphEdge>("line")
      .data(edges)
      .join("line")
      .attr("stroke", edgeColor)
      .attr("stroke-opacity", 0.3)
      .attr("stroke-width", 1.5)
      .attr("stroke-dasharray", (d) => (d.inferred ? "5 4" : null));

    const edgeLabel = g
      .append("g")
      .selectAll<SVGTextElement, GraphEdge>("text")
      .data(edges)
      .join("text")
      .text((d) => graphEdgeLabelForNode(d, getNodeId(d.source)))
      .attr("font-size", 10)
      .attr("fill", textColor)
      .attr("text-anchor", "middle")
      .attr("opacity", 0)
      .attr("pointer-events", "none");

    const node = g
      .append("g")
      .selectAll<SVGGElement, GraphNode>("g")
      .data(nodes)
      .join("g")
      .style("cursor", "pointer");

    node
      .append("circle")
      .attr("r", (d) => (d.is_center ? centerNodeRadius : nodeRadius))
      .attr("fill", (d) => (d.is_center ? centerColor : nodeColor))
      .attr("stroke", (d) => (d.is_center ? centerColor : "transparent"))
      .attr("stroke-width", 2)
      .attr("stroke-opacity", 0.3);

    node
      .append("text")
      .text((d) => d.label)
      .attr("dy", (d) =>
        d.is_center ? centerNodeRadius + 14 : nodeRadius + 14,
      )
      .attr("text-anchor", "middle")
      .attr("font-size", isMobile ? 10 : 12)
      .attr("fill", textColor)
      .attr("pointer-events", "none");

    node
      .on("mouseenter", (_event, d) => {
        link
          .attr("stroke", (l) => {
            const srcId = getNodeId(l.source);
            const tgtId = getNodeId(l.target);
            return srcId === d.id || tgtId === d.id
              ? hoverEdgeColor
              : edgeColor;
          })
          .attr("stroke-opacity", (l) => {
            const srcId = getNodeId(l.source);
            const tgtId = getNodeId(l.target);
            return srcId === d.id || tgtId === d.id ? 0.8 : 0.3;
          })
          .attr("stroke-width", (l) => {
            const srcId = getNodeId(l.source);
            const tgtId = getNodeId(l.target);
            return srcId === d.id || tgtId === d.id ? 2.5 : 1.5;
          });

        edgeLabel
          .text((l) => graphEdgeLabelForNode(l, d.id))
          .attr("opacity", (l) => {
            const srcId = getNodeId(l.source);
            const tgtId = getNodeId(l.target);
            return srcId === d.id || tgtId === d.id ? 1 : 0;
          });
      })
      .on("mouseleave", () => {
        link
          .attr("stroke", edgeColor)
          .attr("stroke-opacity", 0.3)
          .attr("stroke-width", 1.5);
        edgeLabel
          .text((l) => graphEdgeLabelForNode(l, getNodeId(l.source)))
          .attr("opacity", 0);
      });

    node.on("click", (event, d) => {
      event.stopPropagation();

      if (event.metaKey || event.ctrlKey) {
        navigate(`/vaults/${vaultId}/contacts/${d.id}`);
        return;
      }

      setSelectedNodes((prev) => {
        let next: string[];
        if (prev.includes(d.id)) {
          next = prev.filter((id) => id !== d.id);
        } else if (prev.length >= 2) {
          next = [d.id];
        } else {
          next = [...prev, d.id];
        }
        fetchKinship(next);
        return next;
      });
    });

    node.on("dblclick", (event, d) => {
      event.stopPropagation();
      event.preventDefault();
      navigate(`/vaults/${vaultId}/contacts/${d.id}`);
    });

    const drag = d3
      .drag<SVGGElement, GraphNode>()
      .on(
        "start",
        (event: d3.D3DragEvent<SVGGElement, GraphNode, GraphNode>, d) => {
          if (!event.active) simulation.alphaTarget(0.3).restart();
          d.fx = d.x;
          d.fy = d.y;
        },
      )
      .on(
        "drag",
        (event: d3.D3DragEvent<SVGGElement, GraphNode, GraphNode>, d) => {
          userMovedView = true;
          d.fx = event.x;
          d.fy = event.y;
        },
      )
      .on(
        "end",
        (event: d3.D3DragEvent<SVGGElement, GraphNode, GraphNode>, d) => {
          if (!event.active) simulation.alphaTarget(0);
          d.fx = null;
          d.fy = null;
        },
      );
    node.call(drag);

    const simulation = d3
      .forceSimulation(nodes)
      .force(
        "link",
        d3
          .forceLink<GraphNode, GraphEdge>(edges)
          .id((d) => d.id)
          .distance(linkDistance),
      )
      .force("charge", d3.forceManyBody().strength(chargeStrength))
      .force("center", d3.forceCenter(width / 2, canvasHeight / 2))
      .force("collision", d3.forceCollide().radius(nodeRadius + 10));

    // Large vaults spread far beyond the canvas: zoom out just enough for every
    // node to be visible, until the reader takes over the view.
    const fitToView = () => {
      if (userMovedView || nodes.length === 0) return;
      const xs = nodes.map((n) => n.x ?? 0);
      const ys = nodes.map((n) => n.y ?? 0);
      const pad = nodeRadius + 40;
      const minX = Math.min(...xs) - pad;
      const maxX = Math.max(...xs) + pad;
      const minY = Math.min(...ys) - pad;
      const maxY = Math.max(...ys) + pad;
      const scale = Math.min(
        1,
        width / Math.max(maxX - minX, 1),
        canvasHeight / Math.max(maxY - minY, 1),
      );
      const transform = d3.zoomIdentity
        .translate(width / 2, canvasHeight / 2)
        .scale(Math.max(scale, 0.05))
        .translate(-(minX + maxX) / 2, -(minY + maxY) / 2);
      svg.call(zoom.transform, transform);
    };

    resizeViewportRef.current = (nextWidth, nextHeight) => {
      if (nextWidth === width && nextHeight === canvasHeight) return;
      width = nextWidth;
      canvasHeight = nextHeight;
      svg.attr("viewBox", `0 0 ${width} ${canvasHeight}`);
      // forceCenter only acts on ticks, so moving it leaves a settled layout
      // where it is; only a running layout drifts to the new middle.
      simulation.force("center", d3.forceCenter(width / 2, canvasHeight / 2));
      fitToView();
    };
    // Re-fit while the layout is still moving, then once more when it settles.
    let ticks = 0;
    simulation.on("end", fitToView);

    simulation.on("tick", () => {
      ticks += 1;
      if (ticks % 5 === 0) fitToView();
      link
        .attr("x1", (d) => (d.source as GraphNode).x ?? 0)
        .attr("y1", (d) => (d.source as GraphNode).y ?? 0)
        .attr("x2", (d) => (d.target as GraphNode).x ?? 0)
        .attr("y2", (d) => (d.target as GraphNode).y ?? 0);

      edgeLabel
        .attr(
          "x",
          (d) =>
            (((d.source as GraphNode).x ?? 0) +
              ((d.target as GraphNode).x ?? 0)) /
            2,
        )
        .attr(
          "y",
          (d) =>
            (((d.source as GraphNode).y ?? 0) +
              ((d.target as GraphNode).y ?? 0)) /
              2 -
            6,
        );

      node.attr("transform", (d) => `translate(${d.x ?? 0},${d.y ?? 0})`);
    });

    return () => {
      resizeViewportRef.current = null;
      simulation.stop();
    };
  }, [
    graphData,
    token.colorText,
    token.colorBorder,
    token.colorPrimary,
    token.colorTextTertiary,
    token.colorInfo,
    navigate,
    vaultId,
    containerNodeRef,
    getNodeId,
    fetchKinship,
  ]);

  // Window resizes and full screen change the canvas size. Moving the viewport
  // keeps the reader's zoom, pan and dragged nodes; a redraw would discard them.
  useEffect(() => {
    const container = containerNodeRef.current;
    if (!container) return;
    resizeViewportRef.current?.(
      containerWidth || container.clientWidth,
      height,
    );
  }, [containerWidth, height, containerNodeRef]);

  useEffect(() => {
    if (!svgRef.current || !graphData) return;
    const svg = d3.select(svgRef.current);

    const edgeColor = token.colorBorder;
    const centerColor = token.colorPrimary;
    const nodeColor = token.colorTextTertiary;
    const selectedColor = "#f59e0b";
    const highlightEdgeColor = "#ef4444";

    svg.selectAll<SVGCircleElement, GraphNode>("circle").attr("fill", (d) => {
      if (selectedNodes.includes(d.id)) return selectedColor;
      if (d.is_center) return centerColor;
      return nodeColor;
    });

    if (kinship && kinship.path && kinship.path.length > 1) {
      const pathSet = new Set(kinship.path);
      svg
        .selectAll<SVGLineElement, GraphEdge>("line")
        .attr("stroke", (l) => {
          const srcId = getNodeId(l.source);
          const tgtId = getNodeId(l.target);
          if (pathSet.has(srcId) && pathSet.has(tgtId)) {
            for (let i = 0; i < kinship.path.length - 1; i++) {
              if (
                (kinship.path[i] === srcId && kinship.path[i + 1] === tgtId) ||
                (kinship.path[i] === tgtId && kinship.path[i + 1] === srcId)
              ) {
                return highlightEdgeColor;
              }
            }
          }
          return edgeColor;
        })
        .attr("stroke-opacity", (l) => {
          const srcId = getNodeId(l.source);
          const tgtId = getNodeId(l.target);
          if (pathSet.has(srcId) && pathSet.has(tgtId)) return 0.9;
          return 0.3;
        })
        .attr("stroke-width", (l) => {
          const srcId = getNodeId(l.source);
          const tgtId = getNodeId(l.target);
          if (pathSet.has(srcId) && pathSet.has(tgtId)) return 3;
          return 1.5;
        });
    } else {
      svg
        .selectAll<SVGLineElement, GraphEdge>("line")
        .attr("stroke", edgeColor)
        .attr("stroke-opacity", 0.3)
        .attr("stroke-width", 1.5);
    }
  }, [
    selectedNodes,
    kinship,
    graphData,
    token.colorBorder,
    token.colorPrimary,
    token.colorTextTertiary,
    getNodeId,
  ]);

  if (loading) {
    return (
      <div style={{ display: "flex", justifyContent: "center", padding: 40 }}>
        <Spin />
      </div>
    );
  }

  if (error || !graphData || !graphData.nodes?.length) {
    return (
      <Empty
        description={emptyDescription ?? t("modules.relationships.graph_empty")}
      />
    );
  }

  return (
    <div ref={containerRef} style={{ position: "relative" }}>
      <svg
        ref={svgRef}
        style={{
          width: "100%",
          height,
          background: token.colorBgContainer,
          borderRadius: token.borderRadiusLG,
          border: `1px solid ${token.colorBorderSecondary}`,
        }}
      />

      <div
        style={{
          display: "flex",
          justifyContent: "space-between",
          alignItems: "center",
          padding: "8px 12px",
          fontSize: 12,
          color: token.colorTextSecondary,
        }}
      >
        <Text type="secondary" style={{ fontSize: 12 }}>
          {selectedNodes.length === 0 &&
            t("modules.relationships.click_to_calculate")}
          {selectedNodes.length === 1 &&
            t("modules.relationships.click_to_calculate")}
          {selectedNodes.length === 2 && kinshipLoading && (
            <Spin size="small" />
          )}
          {selectedNodes.length === 2 &&
            !kinshipLoading &&
            kinship &&
            t("modules.relationships.kinship_degree", {
              degree: kinship.degree,
            })}
          {selectedNodes.length === 2 &&
            !kinshipLoading &&
            !kinship &&
            t("modules.relationships.kinship_no_path")}
        </Text>
        <div style={{ display: "flex", alignItems: "center", gap: 12 }}>
          {graphData.edges.some((edge) => edge.inferred) && (
            <Text
              type="secondary"
              style={{
                display: "inline-flex",
                alignItems: "center",
                gap: 5,
                fontSize: 11,
              }}
            >
              <span
                aria-hidden="true"
                style={{
                  width: 18,
                  borderTop: `1px dashed ${token.colorTextSecondary}`,
                }}
              />
              {t("modules.relationships.inferred_hint")}
            </Text>
          )}
          <Text type="secondary" style={{ fontSize: 11 }}>
            {t("modules.relationships.navigate_hint")}
          </Text>
        </div>
      </div>
    </div>
  );
}
