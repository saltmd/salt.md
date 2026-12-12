import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { ApiError, api } from '../api';
import { collectionDefaults } from '../collectionDefaults';
import { filterIsArmed, filterValues, matchesFilter } from '../collectionFilters';
import { onRefresh } from '../pwa';
import Portal from './Portal';
import { useBoardDrag } from '../boardDrag';
import { useBoardUndo } from '../boardUndo';
import { isTypingTarget } from '../keys';
import { tagColorClass } from '../tags';
import { compare, firstWeekday, formatDay, formatMonth, isReadableDay, resolveSmartDate, timeOf, toDayString, today, weekdayNames } from '../format';
import { plural, t } from '../i18n';
import { imeComposing } from '../keys';
import { confirm, promptText } from '../dialog';
import type {
  CollectionConfig,
  Filter,
  FilterOp,
  Page,
  PageMeta,
  PropDef,
  PropOption,
  PropType,
  Sort,
  User as AuthUser,
  ViewDef,
} from '../types';
import PropertyValue, { DateTimeInput, PersonChip, PersonStack, idList, loadMembers, loadRelationOptions, type Member, type RelOption } from './PropertyValue';
import { useCurrentUser } from '../userContext';
import { initials, nameColor } from './CommentsPanel';
import { openCollectionRow, openPageAux } from '../pageOpen';
import { readViewId, readViewScroll, writeViewId, writeViewScroll } from '../pageUiState';
import { AgentDot } from './AgentBadge';
import { planCard, isBlank, zoneOf, contactKind, needsLabel } from '../cardLayout';
import SchemaEditor from './SchemaEditor';
import GalleryView from './GalleryView';
import ListView from './ListView';
import { PageIcon } from '../pageIcon';
import { toast } from '../toast';
import {
  Table2,
  Columns3,
  LayoutGrid,
  CalendarDays,
  List,
  Settings2,
  Plus,
  Filter as FilterIcon,
  ArrowUpDown,
  Eye,
  EyeOff,
  AlignLeft,
  Calendar,
  Hash,
  CircleDot,
  Tags,
  SquareCheck,
  User,
  Link2,
  Sigma,
  ClipboardList,
  Check,
  Send,
  Share2,
  Globe,
  GanttChartSquare,
  MessageSquare,
  Mail,
  Phone,
  MapPin,
  CornerUpRight,
  MoreHorizontal,
  Pencil,
  Trash2,
  SquareArrowOutUpRight,
  ExternalLink,
  ArrowLeft,
  ArrowRight, History} from 'lucide-react';

// Small type glyph shown next to each property (Notion-style visibility panel).
function propTypeIcon(t: PropDef['type']) {
  const s = 14;
  switch (t) {
    case 'select':
      return <CircleDot size={s} />;
    case 'multiselect':
      return <Tags size={s} />;
    case 'date':
      return <Calendar size={s} />;
    case 'number':
      return <Hash size={s} />;
    case 'checkbox':
      return <SquareCheck size={s} />;
    case 'person':
      return <User size={s} />;
    case 'relation':
      return <Link2 size={s} />;
    case 'rollup':
    case 'formula':
      return <Sigma size={s} />;
    case 'lastActivity':
      return <History size={s} />;
    default:
      return <AlignLeft size={s} />;
  }
}

/** A collection shown inside a document rather than as its own page.
 *
 *  The rows stay the collection's: an edit in an embed is an edit everywhere.
 *  What an embed keeps to itself is how it LOOKS at them — which view, and the
 *  filters and sort it applies there — so filtering the Tasks embedded in
 *  Project A to Project A no longer filters Tasks for everybody, everywhere
 *  (#26). A view without an entry shows what the collection's view says, which
 *  is every embed written before this existed. */
export interface EmbedState {
  viewId: string;
  views: Record<string, { filters?: Filter[]; sort?: ViewDef['sort'] }>;
  onViewId: (viewId: string) => void;
  onView: (viewId: string, patch: { filters?: Filter[]; sort?: ViewDef['sort'] }) => void;
}

interface Props {
  collectionId: string;
  pages: Map<string, PageMeta>;
  tagColors: Record<string, string>;
  onNavigate: (id: string) => void;
  /** ⌘/Ctrl-click and middle-click on a row open a second tab; a plain click
   *  navigates the one you are in (see pageOpen). */
  onOpenInNewTab?: (id: string) => void;
  onPagesChanged: () => void;
  embed?: EmbedState;
}

export { filterIsArmed, filterValues } from '../collectionFilters';

interface Row {
  id: string;
  title: string;
  icon: string;
  cover: string;
  props: Record<string, unknown>;
  position: number;
  tags?: string[];
}

const UNSET = '__unset__';

// The value to store for a group option, respecting the property's type.
// A relation holds an array of ids, same shape as a multiselect — dragging a
// card into the "salt.md" column therefore means "this task belongs to salt.md".
function groupValueFor(schema: PropDef[], propId: string, optId: string): unknown {
  const prop = schema.find((p) => p.id === propId);
  const multiple = prop?.type === 'multiselect' || prop?.type === 'relation' ||
    (prop?.type === 'person' && prop.personMultiple);
  if (optId === UNSET) return multiple ? [] : '';
  return multiple ? [optId] : optId;
}

// Apply a view's filters and sort to the row set.
function applyView(rows: Row[], view: ViewDef, schema: PropDef[], currentUser: AuthUser | null = null): Row[] {
  const dateProps = new Set(schema.filter((p) => p.type === 'date').map((p) => p.id));
  const numberProps = new Set(schema.filter((p) => p.type === 'number').map((p) => p.id));
  const personProps = new Set(schema.filter((p) => p.type === 'person').map((p) => p.id));
  let out = rows;
  for (const f of view.filters ?? []) {
    const isDate = dateProps.has(f.property);
    const isNumber = numberProps.has(f.property);
    const isPerson = personProps.has(f.property);
    out = out.filter((r) => matchesFilter(r, f, isDate, isNumber, isPerson, currentUser));
  }
  const sort = view.sort;
  if (sort) {
    out = [...out].sort((a, b) => {
      const av = a.props[sort.property];
      const bv = b.props[sort.property];
      const as = Array.isArray(av) ? av.join(',') : String(av ?? '');
      const bs = Array.isArray(bv) ? bv.join(',') : String(bv ?? '');
      const cmp = typeof av === 'number' && typeof bv === 'number' ? av - bv : compare(as, bs);
      return sort.dir === 'desc' ? -cmp : cmp;
    });
  }
  return out;
}

export default function CollectionView({ collectionId, pages, tagColors, onNavigate, onOpenInNewTab, onPagesChanged, embed }: Props) {
  // Who "@me" is in a person filter, and who a new row made under one goes to.
  const currentUser = useCurrentUser();
  const collectionRef = useRef(collectionId);
  collectionRef.current = collectionId;
  const [config, setConfig] = useState<CollectionConfig | null>(null);
  const [rows, setRows] = useState<Row[]>([]);
  // A full page remembers its view across tab switches and reloads (see
  // pageUiState). An embed never touches that store: its view lives in the
  // block itself, and borrowing the page's would couple every embed of the
  // collection to the last visited page.
  const [viewId, setViewId] = useState<string>(() => embed?.viewId ?? (embed ? '' : (readViewId(collectionId) ?? '')));
  const pickView = (id: string) => {
    setViewId(id);
    // An embed keeps its view to itself; a full page remembers it across tab
    // switches and reloads (see pageUiState).
    if (!embed) writeViewId(collectionId, id);
    embed?.onViewId(id);
  };
  const [schemaOpen, setSchemaOpen] = useState(false);

  // Open comments per row. Trello shows on every card whether anything was
  // discussed there — on a sales board the course of the conversation sits
  // exactly there and not in the description. In ONE query for the whole
  // workspace, not per card (see handleCommentCounts).
  const [commentCounts, setCommentCounts] = useState<Record<string, number>>({});
  const workspaceId = pages.get(collectionId)?.workspaceId ?? '';
  // For the listener below, which must not resubscribe on every change.
  const rowsNow = useRef(rows);
  rowsNow.current = rows;
  useEffect(() => {
    if (!workspaceId) return;
    let alive = true;
    // Answers can arrive out of order; only the newest request may paint.
    let latest = 0;
    let timer = 0;
    const load = () => {
      const request = ++latest;
      void api.commentCounts(workspaceId).then((counts) => { if (alive && request === latest) setCommentCounts(counts); }).catch(() => {});
    };
    // Every comment in the workspace is announced here, and each reload checks
    // every commented page. Only a comment on one of this board's own rows
    // changes what it shows, and an agent posting thirty in a row should cost
    // one reload, not thirty.
    const soon = () => {
      window.clearTimeout(timer);
      timer = window.setTimeout(load, 250);
    };
    const onComment = (e: Event) => {
      const pageId = (e as CustomEvent<string>).detail;
      if (rowsNow.current.some((r) => r.id === pageId)) soon();
    };
    load();
    window.addEventListener('salt:comments-live', onComment);
    window.addEventListener('salt:comments-refresh', soon);
    return () => {
      alive = false;
      window.clearTimeout(timer);
      window.removeEventListener('salt:comments-live', onComment);
      window.removeEventListener('salt:comments-refresh', soon);
    };
    // Deliberately hangs off workspaceId alone: `pages` gets a new identity on
    // every change and would set off an endless loop here.
  }, [workspaceId]);

  // Mirror for the callback below: `embed` is an inline object at some call
  // sites, so depending on it would refetch the config on every render.
  const embedRef = useRef(embed);
  embedRef.current = embed;

  const loadConfig = useCallback(() => {
    void api
      .getCollection(collectionId)
      .then((c) => {
        setConfig(c);
        setViewId((v) => {
          // The open view survives tab switches and reloads; it only falls
          // back when it is gone (a removed view) or was never chosen.
          if (v && c.views.some((x) => x.id === v)) return v;
          const stored = embedRef.current ? null : readViewId(collectionId);
          if (stored && c.views.some((x) => x.id === stored)) return stored;
          return c.views[0]?.id || '';
        });
      });
  }, [collectionId]);

  const [total, setTotal] = useState(0);
  const [addViewOpen, setAddViewOpen] = useState(false);
  const addViewBtnRef = useRef<HTMLButtonElement>(null);
  const [viewMenuFor, setViewMenuFor] = useState<string | null>(null);
  const [addViewPos, setAddViewPos] = useState<React.CSSProperties | null>(null);
  // A right-click on a view's tab opens the same actions the ⋯ holds, for THAT
  // view, at the pointer (#24). The ⋯ only ever acted on the view you are on.
  const [tabMenu, setTabMenu] = useState<{ view: ViewDef; style: React.CSSProperties } | null>(null);
  useLayoutEffect(() => {
    if (!addViewOpen || !addViewBtnRef.current) {
      setAddViewPos(null);
      return;
    }
    const r = addViewBtnRef.current.getBoundingClientRect();
    setAddViewPos({
      position: 'fixed',
      left: Math.max(8, Math.min(r.left, window.innerWidth - 188)),
      top: r.bottom + 4,
      zIndex: 320,
    });
  }, [addViewOpen]);
  const PAGE = 200;

  // Rows are fetched from the server (filtered/paginated there), NOT from the
  // global page list — a database can have tens of thousands of rows that must
  // not choke the sidebar tree load.
  const savedView = config?.views.find((v) => v.id === viewId) ?? config?.views[0];
  // In a document, the embed's own filters and sort stand in for the view's.
  const own = savedView && embed?.views[savedView.id];
  const view0 = savedView && own ? { ...savedView, ...own } : savedView;
  // Server-side filter/sort (real Q25): the view's filters/sort become query
  // params so a 50k-row database is filtered in SQLite, not in the browser.
  // Only finished conditions travel. An unfinished one is not "match nothing",
  // it is "not asked yet".
  const isDateProp = (id: string) => (config?.schema ?? []).some((p) => p.id === id && p.type === 'date');
  const serverFilters = (view0?.filters ?? [])
    .filter((f) => filterIsArmed(f, isDateProp(f.property)))
    .map((f) => ({ property: f.property, op: f.op, value: f.value, values: f.values, value2: f.value2 }));
  const serverSort = view0?.sort ?? null;
  // The viewer's day travels with every row query, so "today" resolves
  // against it and not the server's. Part of the key so a tab left open
  // overnight reloads with the new day.
  const todayStr = today();
  const fsKey = JSON.stringify([serverFilters, serverSort, todayStr]);

  // Loads ALL rows, in steps of 200 one after another. It used to stop at the
  // first page plus a "Load more" button — with the result that a board of 656
  // cards showed "Lost / Refunded 0" while 395 sat there: the column was not
  // empty, it was blind. The steps still protect the server (and draw something
  // on screen early); the epoch discards stale answers if the filter or the
  // database changes meanwhile.
  const epochRef = useRef(0);
  const loadRows = useCallback(async () => {
    const epoch = ++epochRef.current;
    let acc: Row[] = [];
    for (;;) {
      const res = await api.collectionRows(collectionId, {
        limit: PAGE,
        offset: acc.length,
        filters: serverFilters,
        sort: serverSort,
        today: todayStr,
      });
      if (epoch !== epochRef.current) return; // reloaded in the meantime
      const mapped: Row[] = res.rows.map((r) => ({
        id: r.id,
        title: r.title,
        icon: r.icon,
        cover: r.cover || '',
        props: r.props || {},
        position: r.position,
        tags: r.tags ?? [],
      }));
      acc = [...acc, ...mapped];
      setTotal(res.total);
      setRows(acc);
      if (acc.length >= res.total || mapped.length === 0) return;
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [collectionId, fsKey]);

  // Loads ALL rows — but NOT on every change anywhere in the workspace. This
  // effect used to hang off `pages`, and `pages` gets a new identity on every
  // SSE event: a database with 50k rows then crawled itself completely again
  // after somebody else renamed anything. Now only when the database, the
  // filter or the sorting changes.
  useEffect(() => {
    void loadRows();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [collectionId, fsKey]);

  // Somebody else — a person in another browser, or an agent — moved a row in
  // THIS database. Reload it, so a card that gets pushed to "next" moves while
  // you are looking at it instead of on your next refresh.
  //
  // Only for this database, and debounced: an agent writing a batch of rows
  // sends one event per row, and each full reload walks every page of results.
  useEffect(() => {
    let timer: number | undefined;
    const onRows = (e: Event) => {
      if ((e as CustomEvent<string>).detail !== collectionId) return;
      window.clearTimeout(timer);
      // The schema and the views too: the event also stands for a new
      // property or a changed view, and a tab that kept its first copy of
      // those drew the database as it was when it opened.
      timer = window.setTimeout(() => {
        void loadRows();
        loadConfig();
      }, 400);
    };
    window.addEventListener('salt:rows', onRows);
    // Somebody pulled down, or pressed sync. Not debounced and not conditional:
    // they asked for THIS table, now.
    const stopRefresh = onRefresh(() => {
      void loadRows();
      loadConfig();
    });
    return () => {
      window.clearTimeout(timer);
      window.removeEventListener('salt:rows', onRows);
      stopRefresh();
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [collectionId, fsKey]);

  useEffect(loadConfig, [loadConfig]);

  const view = view0;
  const schema = config?.schema ?? [];

  // The open view's tab in sight (#113). A tab remembers its view, so a
  // collection can open on one far along a strip that scrolls sideways on a
  // phone, and the strip stayed at its start with nothing on screen saying
  // which view was open. Only the strip moves: scrollIntoView would scroll the
  // document as well, and pull a reader down to an embedded collection.
  const toolbarRef = useRef<HTMLDivElement>(null);
  useLayoutEffect(() => {
    const tab = toolbarRef.current?.querySelector<HTMLElement>('.view-tab.active');
    // The nearest box that scrolls sideways: the toolbar on a phone, the strip
    // of tabs where that is what scrolls.
    let el = tab?.parentElement ?? null;
    while (tab && el) {
      if (el.scrollWidth > el.clientWidth) {
        const box = el.getBoundingClientRect();
        const r = tab.getBoundingClientRect();
        if (r.left < box.left) el.scrollLeft -= box.left - r.left + 8;
        else if (r.right > box.right) el.scrollLeft += r.right - box.right + 8;
        break;
      }
      if (el === toolbarRef.current) break;
      el = el.parentElement;
    }
  }, [view?.id, config?.views.length]);

  // The inner horizontal scroller (the board's columns, the wide table) keeps
  // its position per view, across tab switches and reloads. The vertical
  // scroll belongs to `.page-body` and is remembered beside it (see Editor).
  const rootRef = useRef<HTMLDivElement>(null);
  // Booleans, not the objects: re-run when the view becomes renderable (the
  // config arrives after the mount, and the first rows after that) — but not
  // on every config save or row page, which would yank a scrolled view back.
  // Without this the effect below fires once while the loader is still up
  // (rootRef is empty) and never again, so returning to a tab restores
  // nothing — the position it was asked to remember is still in the store.
  const viewReady = config !== null;
  const rowsArrived = rows.length > 0;
  useEffect(() => {
    const root = rootRef.current;
    if (!root || !viewId) return;
    // The view's scroller mounts a render behind the state: retry until it is
    // there and wide enough to take the position, then stop touching it.
    let tries = 30;
    let raf = 0;
    const restore = () => {
      const left = readViewScroll(collectionId, viewId);
      if (!left) return;
      const sc = root.querySelector<HTMLElement>('.board, .table-wrap, .tl-scroll');
      if (sc && sc.scrollWidth > sc.clientWidth) {
        sc.scrollLeft = left;
        return;
      }
      if (--tries > 0) raf = requestAnimationFrame(restore);
    };
    raf = requestAnimationFrame(restore);
    // Scroll events do not bubble, but a capture listener on the root still
    // sees the inner scrollers' — and nothing else scrolls down here.
    //
    // Only user moves are remembered (same anchoring ratchet as the vertical
    // scroll in Editor: late content growth shifts scrollLeft without a
    // gesture, and that shift must not become the remembered position).
    let lastGesture = 0;
    const markGesture = () => {
      lastGesture = Date.now();
    };
    const onScroll = (e: Event) => {
      const el = e.target as HTMLElement | null;
      if (
        el instanceof HTMLElement &&
        (el.classList.contains('board') || el.classList.contains('table-wrap') || el.classList.contains('tl-scroll'))
      ) {
        if (Date.now() - lastGesture < 2000) writeViewScroll(collectionId, viewId, el.scrollLeft);
      }
    };
    root.addEventListener('scroll', onScroll, { capture: true, passive: true });
    root.addEventListener('wheel', markGesture, { passive: true });
    root.addEventListener('touchmove', markGesture, { passive: true });
    root.addEventListener('pointerdown', markGesture);
    root.addEventListener('keydown', markGesture);
    return () => {
      cancelAnimationFrame(raf);
      root.removeEventListener('scroll', onScroll, { capture: true });
      root.removeEventListener('wheel', markGesture);
      root.removeEventListener('touchmove', markGesture);
      root.removeEventListener('pointerdown', markGesture);
      root.removeEventListener('keydown', markGesture);
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [collectionId, viewId, viewReady, rowsArrived]);

  // Only the half that changed goes to the server. Sending both put this tab's
  // copy of the schema back on every view change, and that copy is as old as
  // the tab: a property an agent or a colleague added meanwhile vanished again
  // the moment somebody here resized a column.
  const saveConfig = async (next: CollectionConfig) => {
    const patch: Partial<CollectionConfig> = {};
    if (!config || next.schema !== config.schema) patch.schema = next.schema;
    if (!config || next.views !== config.views) patch.views = next.views;
    setConfig(next);
    if (!patch.schema && !patch.views) return;
    await api.putCollection(collectionId, patch);
  };

  const addRow = async (presetProps?: Record<string, unknown>) => {
    // Deliberately does NOT onNavigate() into the new row: creating an item
    // from a collection view should keep you looking at the collection, same
    // as Notion. Opening it is the same click as any other existing row.
    // No title, like a page made anywhere else: the word "Untitled" is what the
    // interface shows for that, in the reader's language. Stored, it stayed
    // English in every language and turned up in search and exports.
    const filters = view?.filters ?? [];
    const props = collectionDefaults(schema, filters, presetProps, currentUser);
    await api.createPage(collectionId, '', 'doc', props);
    const typeOf = (propId: string) => schema.find((p) => p.id === propId)?.type;
    const fits = (f: Filter) => {
      const ty = typeOf(f.property);
      return matchesFilter({ props }, f, ty === 'date', ty === 'number', ty === 'person', currentUser);
    };
    if (!filters.every(fits)) {
      toast(t("The new row does not match this view's filters, so it is not shown here."));
    }
    onPagesChanged();
  };

  // Persist an inline change to a select/multiselect property's options (create,
  // recolour, delete) — the cell editor edits the schema, not just the value.
  const setPropOptions = (propId: string, options: PropOption[]) => {
    if (!config) return;
    void saveConfig({
      ...config,
      schema: config.schema.map((p) => (p.id === propId ? { ...p, options } : p)),
    });
  };

  // Requests that answer later reload with the view as it is then, not as it
  // was when they started: the reader may have switched views or filters.
  const loadRowsRef = useRef(loadRows);
  loadRowsRef.current = loadRows;
  const boardUndo = useBoardUndo(collectionId, view?.type === 'board', () => loadRowsRef.current());
  const canDropOnCollection = (rowId: string, destinationId: string) => {
    const target = pages.get(destinationId);
    if (!workspaceId || target?.workspaceId !== workspaceId || destinationId === collectionId) return false;
    for (let parent = target.parentId; parent; parent = pages.get(parent)?.parentId ?? null) {
      if (parent === rowId) return false;
    }
    return true;
  };

  const moveToCollection = (rowId: string, destinationId: string) => {
    const name = pages.get(destinationId)?.title || t('Untitled');
    // The check runs inside the undo queue, so an undo pressed before it
    // answers belongs to this move rather than reverting the one before it.
    boardUndo.move(async () => {
      try {
        // Ask first only when the destination would not show something the
        // card holds now; a move that carries everything over goes straight on.
        // The server refuses a move whose effects changed after the reader
        // confirmed them, and then the reader is asked again.
        for (let attempt = 0; ; attempt++) {
          const check = await api.checkCollectionMove(collectionId, rowId, destinationId);
          if (check.hidden.length || check.relations.length) {
            const parts: string[] = [];
            if (check.hidden.length) {
              parts.push(t('“{name}” will not show these values of the card:', { name }) + '\n' + check.hidden.join(', '));
            }
            if (check.relations.length) {
              parts.push(
                t('These relations keep pointing at the card but can no longer pick it:') + '\n' +
                check.relations.map((r) => `${r.collection || t('Untitled')} › ${r.property}`).join('\n'),
              );
            }
            parts.push(t('Nothing is lost: moving the card back shows everything again.'));
            if (!(await confirm(parts.join('\n\n'), { confirmText: t('Move anyway') }))) return;
          }
          let moved;
          try {
            moved = await api.moveCollectionRow(collectionId, rowId, destinationId, { check });
          } catch (err) {
            if (err instanceof ApiError && err.code === 'collection_move_changed' && attempt < 2) continue;
            throw err;
          }
          toast(t('Moved to “{name}”', { name }));
          // The live stream normally removes the card; without it the board
          // would keep showing a card that has left.
          if (collectionRef.current === collectionId) void loadRowsRef.current().catch(() => {});
          return async () => {
            await api.moveCollectionRow(destinationId, rowId, collectionId, {
              restore: { position: moved.fromPosition, expectedPosition: moved.position, expectedPlacement: moved.placement, placement: moved.fromPlacement },
            });
          };
        }
      } catch (err) {
        toast((err as Error).message || t('Moving failed'));
      }
    });
  };
  const setRowProp = async (rowId: string, propId: string, value: unknown) => {
    // A queued move still saves after navigation, but must not paint its old
    // collection into the new one or start an old row query after a failure.
    if (collectionRef.current === collectionId) {
      setRows((prev) =>
        prev.map((r) => (r.id === rowId ? { ...r, props: { ...r.props, [propId]: value } } : r)),
      );
    }
    // Send only the changed key (field-level merge) so two devices editing
    // different properties of the same row don't overwrite each other.
    try {
      return await api.updatePage(rowId, { propsPatch: { [propId]: value } });
    } catch {
      toast(t('Change not saved'));
      if (collectionRef.current === collectionId) await loadRowsRef.current().catch(() => {});
    }
  };

  // Setting the group property from a drag/preset respects the property type:
  // a multi-select stores an array, a select stores a scalar.
  // Throwing a row away from the board. Asked for by name, because a card
  // carries no undo affordance of its own and the trash is not visible from
  // here — unlike the sidebar, where you can at least see what vanished.
  //
  // Nothing is destroyed: set_trashed is reversible, and the row list refreshes
  // from the rows event the server sends, so a second screen loses the card too.
  const trashRow = async (id: string, title: string) => {
    const ok = await confirm(
      t('Move “{title}” to the trash?', { title: title || t('Untitled') }),
      { confirmText: t('Move to trash'), danger: true },
    );
    if (!ok) return;
    try {
      await api.trashPage(id);
      await loadRows();
      onPagesChanged();
    } catch (e) {
      toast((e as Error).message || t('Could not be moved to the trash'));
    }
  };

  const setGroupValue = (rowId: string, propId: string, optId: string) => {
    const prop = schema.find((p) => p.id === propId);
    const multiple = prop?.type === 'multiselect' || prop?.type === 'relation';
    const value = multiple ? (optId === UNSET ? [] : [optId]) : (optId === UNSET ? '' : optId);
    // On screen at once. The save waits its turn in the undo queue, and a card
    // that moved only when its save came up lagged behind every save before it
    // (two seconds behind a slow one). setRowProp paints again when the save
    // runs, which puts back a move that an undo's reload has painted over.
    setRows((prev) =>
      prev.map((r) => (r.id === rowId ? { ...r, props: { ...r.props, [propId]: value } } : r)),
    );
    boardUndo.move(async () => {
      const saved = await setRowProp(rowId, propId, value);
      if (saved?.changeId) return boardUndo.undoProperties(saved.changeId);
    });
  };

  if (!config || !view) return <div className="editor-loading" />;

  const updateView = (patch: Partial<ViewDef>) => {
    // An embed keeps its filters and sort to itself (#26): set inside a
    // document, they must not change the collection's view everywhere else.
    if (embed && ('filters' in patch || 'sort' in patch)) {
      const { filters, sort, ...rest } = patch;
      embed.onView(view.id, {
        ...('filters' in patch ? { filters } : {}),
        ...('sort' in patch ? { sort } : {}),
      });
      if (Object.keys(rest).length === 0) return;
      patch = rest;
    }
    const next = {
      ...config,
      views: config.views.map((v) => (v.id === view.id ? { ...v, ...patch } : v)),
    };
    void saveConfig(next);
  };

  // Renaming and removing a view. Both were MCP-only: the ＋ made views and
  // nothing took them away, so a board somebody added by accident stayed for
  // good. The Properties dialog had three checkboxes for it, but they worked by
  // TYPE — they could not remove one of two boards, and never offered Table,
  // List, Timeline or Form at all.
  const renameView = async (v: ViewDef) => {
    const name = await promptText(t('Rename view'), { defaultValue: v.name, confirmText: t('Rename') });
    setViewMenuFor(null);
    const n = name?.trim();
    if (!n || n === v.name) return;
    void saveConfig({ ...config, views: config.views.map((x) => (x.id === v.id ? { ...x, name: n } : x)) });
  };

  // A collection with no view has nothing to render, so the last one stays.
  const removeView = (v: ViewDef) => {
    setViewMenuFor(null);
    if (config.views.length <= 1) return;
    const rest = config.views.filter((x) => x.id !== v.id);
    void saveConfig({ ...config, views: rest });
    if (v.id === viewId) {
      setViewId(rest[0].id);
      if (!embed) writeViewId(collectionId, rest[0].id);
    }
  };

  // Moving a view along the strip. The ＋ appends and nothing ever moved, so
  // the order a collection ended up with was the order its views happened to be
  // created in — and the one people look at most sat last.
  //
  // Two buttons rather than dragging: a tab strip is a short list, dragging it
  // needs a drop cursor and a touch fallback, and the ⋯ that holds these is
  // already the place the view is renamed and removed. Grey out at the ends
  // instead of hiding, so the pair does not jump around as you shuffle.
  const moveView = (v: ViewDef, delta: -1 | 1) => {
    const at = config.views.findIndex((x) => x.id === v.id);
    const to = at + delta;
    if (at < 0 || to < 0 || to >= config.views.length) return;
    const next = [...config.views];
    [next[at], next[to]] = [next[to], next[at]];
    void saveConfig({ ...config, views: next });
  };

  const addView = (type: ViewDef['type']) => {
    const labels: Record<ViewDef['type'], string> = {
      table: t('Table'),
      board: t('Board'),
      gallery: t('Gallery'),
      calendar: t('Calendar'),
      list: t('List'),
      form: t('Form'),
      timeline: t('Timeline'),
    };
    const nv: ViewDef = { id: 'v' + Math.random().toString(36).slice(2, 9), name: labels[type], type };
    if (type === 'board') nv.groupBy = schema.find((p) => p.type === 'select' || p.type === 'multiselect')?.id;
    if (type === 'calendar') nv.dateProp = schema.find((p) => p.type === 'date')?.id;
    if (type === 'timeline') {
      const dates = schema.filter((p) => p.type === 'date');
      nv.dateProp = dates[0]?.id;
      nv.endDateProp = dates[1]?.id;
    }
    void saveConfig({ ...config, views: [...config.views, nv] });
    setViewId(nv.id);
    if (!embed) writeViewId(collectionId, nv.id);
    setAddViewOpen(false);
  };

  const viewRows = applyView(rows, view, schema, currentUser);
  const emptyLabel =
    rows.length > 0 && viewRows.length === 0
      ? t('No rows match the current filter.')
      : t('No rows yet. Click ＋ New above.');
  const tabIcon = (t: ViewDef['type']) => {
    const sz = 14;
    if (t === 'board') return <Columns3 size={sz} />;
    if (t === 'gallery') return <LayoutGrid size={sz} />;
    if (t === 'calendar') return <CalendarDays size={sz} />;
    if (t === 'list') return <List size={sz} />;
    if (t === 'form') return <ClipboardList size={sz} />;
    if (t === 'timeline') return <GanttChartSquare size={sz} />;
    return <Table2 size={sz} />;
  };

  // Columns hidden in this view are dropped from every renderer.
  const hidden = new Set(view.hidden ?? []);
  const visibleSchema = schema.filter((p) => !hidden.has(p.id));
  // Relation props that point back at this same collection — candidates for the
  // sub-item (task hierarchy) relation that the table can render as a tree.
  const selfRelProps = schema.filter((p) => p.type === 'relation' && p.relationCollection === collectionId);
  // Date props — the timeline's Start/End pickers choose from these.
  const dateProps = schema.filter((p) => p.type === 'date');

  const viewSwitcher = (
    <div className="collection-toolbar" ref={toolbarRef}>
      <div className="view-tabs">
        {config.views.map((v) => (
          <span key={v.id} className="view-tab-wrap">
            <button
              className={'view-tab view-tab--' + v.type + (v.id === view.id ? ' active' : '')}
              onClick={() => pickView(v.id)}
              onDoubleClick={() => {
                if (!embed) void renameView(v);
              }}
              onContextMenu={(e) => {
                // Inside a document the views are the collection's business,
                // reached through "Open as page" — not something a reader of
                // the document should rename or remove by accident.
                if (embed) return;
                e.preventDefault();
                setTabMenu({
                  view: v,
                  style: {
                    position: 'fixed',
                    left: Math.max(8, Math.min(e.clientX, window.innerWidth - 208)),
                    top: Math.max(8, Math.min(e.clientY, window.innerHeight - 180)),
                    right: 'auto',
                    zIndex: 320,
                  },
                });
              }}
            >
              <span className="view-tab-ic">{tabIcon(v.type)}</span>
              {v.name}
            </button>
          </span>
        ))}
        {!embed && (
          <button
            ref={addViewBtnRef}
            className="view-add"
            title={t('Add view')}
            onClick={() => setAddViewOpen((o) => !o)}
          >
            <Plus size={15} />
          </button>
        )}
      </div>
      {tabMenu && (
        <Portal>
          <div className="fs-backdrop" onClick={() => setTabMenu(null)} onContextMenu={(e) => { e.preventDefault(); setTabMenu(null); }} />
          <div className="menu view-tab-menu" style={tabMenu.style}>
            <button onClick={() => { setTabMenu(null); void renameView(tabMenu.view); }}>
              <Pencil size={15} /> {t('Rename view')}
            </button>
            {config.views.length > 1 && (
              <>
                <button
                  disabled={config.views[0]?.id === tabMenu.view.id}
                  onClick={() => { setTabMenu(null); moveView(tabMenu.view, -1); }}
                >
                  <ArrowLeft size={15} /> {t('Move left')}
                </button>
                <button
                  disabled={config.views[config.views.length - 1]?.id === tabMenu.view.id}
                  onClick={() => { setTabMenu(null); moveView(tabMenu.view, 1); }}
                >
                  <ArrowRight size={15} /> {t('Move right')}
                </button>
                <button className="danger" onClick={() => { setTabMenu(null); removeView(tabMenu.view); }}>
                  <Trash2 size={15} /> {t('Remove view')}
                </button>
              </>
            )}
          </div>
        </Portal>
      )}
      {addViewOpen && addViewPos && (
        <Portal>
          <div className="fs-backdrop" onClick={() => setAddViewOpen(false)} />
          <div className="menu view-add-menu" style={addViewPos}>
            {/* `vt`, not `t` — the loop variable would shadow the translate
                function used in the labels right below it. */}
            {(['table', 'board', 'gallery', 'calendar', 'timeline', 'list', 'form'] as const).map((vt) => (
              <button key={vt} onClick={() => addView(vt)}>
                <span className="view-tab-ic">{tabIcon(vt)}</span>
                {{
                  table: t('Table'),
                  board: t('Board'),
                  gallery: t('Gallery'),
                  calendar: t('Calendar'),
                  timeline: t('Timeline'),
                  list: t('List'),
                  form: t('Form'),
                }[vt]}
              </button>
            ))}
          </div>
        </Portal>
      )}
      <div className="collection-actions">
        {view.type === 'timeline' && (
          <>
            <select
              className="subitems-select"
              title={t('Start date for the bars')}
              value={view.dateProp ?? ''}
              onChange={(e) => updateView({ dateProp: e.target.value || undefined })}
            >
              <option value="">{t('Start: (none)')}</option>
              {dateProps.map((p) => (
                <option key={p.id} value={p.id}>
                  {t('Start:')} {p.name}
                </option>
              ))}
            </select>
            <select
              className="subitems-select"
              title={t('End date for the bars (blank = one-day bars)')}
              value={view.endDateProp ?? ''}
              onChange={(e) => updateView({ endDateProp: e.target.value || undefined })}
            >
              <option value="">{t('End: (none)')}</option>
              {dateProps.map((p) => (
                <option key={p.id} value={p.id}>
                  {t('End:')} {p.name}
                </option>
              ))}
            </select>
          </>
        )}
        {view.type === 'table' && selfRelProps.length > 0 && (
          <select
            className="subitems-select"
            title={t('Sub-item relation for the tree view')}
            value={view.subItemProp ?? ''}
            onChange={(e) => updateView({ subItemProp: e.target.value || undefined })}
          >
            <option value="">{t('No sub-items')}</option>
            {selfRelProps.map((p) => (
              <option key={p.id} value={p.id}>
                ⿴ {p.name}
              </option>
            ))}
          </select>
        )}
        {view.type !== 'form' && <FilterSortControls schema={schema} view={view} onChange={updateView} />}
        {/* What the collection IS — its columns, its properties, its views —
            is edited on its own page. An embed is a window onto the rows, and
            carrying the whole toolbar into a document made it look like a
            second copy of the collection (#22). */}
        {!embed && <ColumnsControl schema={schema} view={view} onChange={updateView} />}
        {!embed && (
          <button className="btn-sm" onClick={() => setSchemaOpen(true)}>
            <Settings2 size={14} /> {t('Properties')}
          </button>
        )}
        {/* Renaming and removing the view you are on. It sat inside the tab as a
            ⋯ first, which looked like a smudge in the pill and had to reserve
            room in a row where nothing else does. This bar is already "settings
            for the current view" — filter, sort, group, columns — so it is
            where the last two belong. */}
        {!embed && (
        <div className="view-menu-wrap">
          <button
            className="btn-sm"
            title={t('View options')}
            onClick={() => setViewMenuFor((cur) => (cur ? null : view.id))}
          >
            <MoreHorizontal size={14} />
          </button>
          {viewMenuFor === view.id && (
            <>
              <div className="fs-backdrop" onClick={() => setViewMenuFor(null)} />
              <div className="menu view-tab-menu">
                <button onClick={() => void renameView(view)}>
                  <Pencil size={15} /> {t('Rename view')}
                </button>
                {config.views.length > 1 && (
                  <>
                    <button
                      disabled={config.views[0]?.id === view.id}
                      onClick={() => moveView(view, -1)}
                    >
                      <ArrowLeft size={15} /> {t('Move left')}
                    </button>
                    <button
                      disabled={config.views[config.views.length - 1]?.id === view.id}
                      onClick={() => moveView(view, 1)}
                    >
                      <ArrowRight size={15} /> {t('Move right')}
                    </button>
                  </>
                )}
                {config.views.length > 1 && (
                  <button className="danger" onClick={() => removeView(view)}>
                    <Trash2 size={15} /> {t('Remove view')}
                  </button>
                )}
              </div>
            </>
          )}
        </div>
        )}
        {view.type !== 'form' && (
          <button className="btn-sm primary" onClick={() => void addRow()}>
            <Plus size={14} /> {t('New')}
          </button>
        )}
      </div>
    </div>
  );

  return (
    <div
      ref={rootRef}
      onPointerDownCapture={boardUndo.activate}
      onFocusCapture={boardUndo.activate}
      className={
        'collection-scroll' +
        (view.type === 'board' ? ' is-board' : '') +
        (embed ? ' is-embed' : '') +
        (embed && (view.filters ?? []).some((f) => filterIsArmed(f, isDateProp(f.property))) ? ' is-filtered' : '')
      }
    >
      {viewSwitcher}
      {view.type === 'form' ? (
        <FormView
          collectionId={collectionId}
          schema={visibleSchema}
          view={view}
          onUpdateView={updateView}
          onSubmitted={onPagesChanged}
        />
      ) : view.type === 'board' ? (
        <BoardView
          rows={viewRows}
          schema={visibleSchema}
          allProps={schema}
          groupBy={view.groupBy || schema.find((p) => p.type === 'select')?.id || ''}
          tagColors={tagColors}
          commentCounts={commentCounts}
          onNavigate={onNavigate}
          onOpenInNewTab={onOpenInNewTab}
          onSetProp={setRowProp}
          onSetOptions={setPropOptions}
          inEditor={!!embed}
          onDrop={(rowId, groupBy, optId) => {
            void setGroupValue(rowId, groupBy, optId);
          }}
          canDropOnCollection={canDropOnCollection}
          onDropOnCollection={moveToCollection}
          onTrashRow={trashRow}
          onAddInColumn={(groupBy, optId) =>
            void addRow({ [groupBy]: groupValueFor(schema, groupBy, optId) })
          }
        />
      ) : view.type === 'gallery' ? (
        <GalleryView
          rows={viewRows}
          schema={visibleSchema}
          emptyLabel={emptyLabel}
          tagColors={tagColors}
          onNavigate={onNavigate}
          onOpenInNewTab={onOpenInNewTab}
          onSetProp={setRowProp}
          onSetOptions={setPropOptions}
        />
      ) : view.type === 'calendar' ? (
        <CalendarView
          rows={viewRows}
          schema={visibleSchema}
          dateProp={view.dateProp || schema.find((p) => p.type === 'date')?.id || ''}
          tagColors={tagColors}
          onNavigate={onNavigate}
          onOpenInNewTab={onOpenInNewTab}
        />
      ) : view.type === 'list' ? (
        <ListView
          rows={viewRows}
          schema={visibleSchema}
          emptyLabel={emptyLabel}
          tagColors={tagColors}
          onNavigate={onNavigate}
          onOpenInNewTab={onOpenInNewTab}
          onSetProp={setRowProp}
          onSetOptions={setPropOptions}
        />
      ) : view.type === 'timeline' ? (
        <TimelineView
          rows={viewRows}
          schema={visibleSchema}
          startProp={view.dateProp || schema.find((p) => p.type === 'date')?.id || ''}
          endProp={view.endDateProp || ''}
          tagColors={tagColors}
          onNavigate={onNavigate}
          onOpenInNewTab={onOpenInNewTab}
        />
      ) : (
        <TableView
          rows={viewRows}
          schema={visibleSchema}
          emptyLabel={emptyLabel}
          tagColors={tagColors}
          subItemProp={
            view.subItemProp && selfRelProps.some((p) => p.id === view.subItemProp) ? view.subItemProp : undefined
          }
          colWidths={view.colWidths}
          onSetColWidths={(colWidths) => updateView({ colWidths })}
          onNavigate={onNavigate}
          onOpenInNewTab={onOpenInNewTab}
          onSetProp={setRowProp}
          onSetOptions={setPropOptions}
        />
      )}
      {schemaOpen && (
        <SchemaEditor
          config={config}
          collections={[...pages.values()]
            // A template is a snapshot, not a database rows can point at.
            .filter((p) => p.type === 'collection' && !p.trashed && !p.isTemplate)
            .map((p) => ({ id: p.id, title: p.title }))}
          onSave={saveConfig}
          onClose={() => setSchemaOpen(false)}
        />
      )}
    </div>
  );
}

// ---- Form view ----
// A Notion-style form: renders the collection's editable properties as fields;
// submitting creates a new row with the entered values. Computed types
// (relation/rollup/formula) can't be filled in and are skipped.
const FORM_TYPES: PropType[] = ['text', 'number', 'select', 'multiselect', 'date', 'checkbox', 'person'];

function FormView({
  collectionId,
  schema,
  view,
  onUpdateView,
  onSubmitted,
}: {
  collectionId: string;
  schema: PropDef[];
  view: ViewDef;
  onUpdateView: (patch: Partial<ViewDef>) => void;
  onSubmitted: () => void;
}) {
  const fields = schema.filter((p) => FORM_TYPES.includes(p.type));
  const [title, setTitle] = useState('');
  const [values, setValues] = useState<Record<string, unknown>>({});
  const [busy, setBusy] = useState(false);
  const [done, setDone] = useState(false);
  const [shared, setShared] = useState(false);
  const [shareUrl, setShareUrl] = useState<string | null>(null);
  const [shareBusy, setShareBusy] = useState(false);

  useEffect(() => {
    api.formShareStatus(collectionId).then((s) => setShared(s.shared)).catch(() => {});
  }, [collectionId]);

  const doShare = async () => {
    setShareBusy(true);
    try {
      const { url } = await api.createFormShare(collectionId);
      // Backend returns an absolute URL on the external domain when one is
      // configured; only fall back to the current origin for a bare path.
      const full = url.startsWith('http') ? url : window.location.origin + url;
      setShareUrl(full);
      setShared(true);
      try {
        await navigator.clipboard?.writeText(full);
        toast(t('Public link copied'));
      } catch {
        toast(t('Public link created'));
      }
    } catch {
      toast(t('Sharing failed'));
    } finally {
      setShareBusy(false);
    }
  };

  const doUnshare = async () => {
    setShareBusy(true);
    try {
      await api.deleteFormShare(collectionId);
      setShared(false);
      setShareUrl(null);
      toast(t('Public link revoked'));
    } catch {
      toast(t('That did not work'));
    } finally {
      setShareBusy(false);
    }
  };

  const set = (id: string, v: unknown) => setValues((prev) => ({ ...prev, [id]: v }));
  const reset = () => {
    setTitle('');
    setValues({});
    setDone(false);
  };

  const submit = async () => {
    if (!title.trim() || busy) return;
    setBusy(true);
    try {
      const props: Record<string, unknown> = {};
      for (const f of fields) {
        const v = values[f.id];
        if (v === undefined || v === '' || v === null) continue;
        if (Array.isArray(v) && v.length === 0) continue;
        props[f.id] = v;
      }
      await api.createPage(collectionId, title.trim(), 'doc', props);
      onSubmitted();
      setDone(true);
    } catch {
      toast(t('Sending failed'));
    } finally {
      setBusy(false);
    }
  };

  if (done) {
    return (
      <div className="form-view">
        <div className="form-card form-done">
          <div className="form-done-ic">
            <Check size={30} />
          </div>
          <h2>{t('Sent')}</h2>
          <p>{t('Your answer has been saved.')}</p>
          <button className="btn-sm primary" onClick={reset}>
            {t('Send another answer')}
          </button>
        </div>
      </div>
    );
  }

  return (
    <div className="form-view">
      <div className="form-card">
        <div className="form-share-bar">
          {!shared ? (
            <button className="btn-sm" disabled={shareBusy} onClick={() => void doShare()}>
              <Share2 size={14} /> {t('Share publicly')}
            </button>
          ) : (
            <>
              <span className="form-share-live">
                <Globe size={13} /> {t('Public')}
              </span>
              <button className="btn-sm" disabled={shareBusy} onClick={() => void doShare()}>
                {t('Copy link')}
              </button>
              <button className="btn-sm" disabled={shareBusy} onClick={() => void doUnshare()}>
                {t('Revoke')}
              </button>
            </>
          )}
        </div>
        {shareUrl && (
          <input
            className="form-share-url"
            readOnly
            value={shareUrl}
            onFocus={(e) => e.currentTarget.select()}
          />
        )}
        <input
          className="form-heading"
          value={view.formTitle ?? ''}
          placeholder={t('Form')}
          onChange={(e) => onUpdateView({ formTitle: e.target.value })}
        />
        <textarea
          className="form-desc"
          value={view.formDesc ?? ''}
          placeholder={t('Description (optional): explains what the form is for.')}
          rows={2}
          onChange={(e) => onUpdateView({ formDesc: e.target.value })}
        />
        <div className="form-fields">
          <label className="form-field">
            <span className="form-label">
              {t('Title')} <b className="form-req">*</b>
            </span>
            <input
              className="form-input"
              value={title}
              placeholder={t('Name of the entry')}
              onChange={(e) => setTitle(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === 'Enter' && !imeComposing(e)) void submit();
              }}
            />
          </label>
          {fields.map((f) => (
            <label key={f.id} className={'form-field' + (f.type === 'checkbox' ? ' form-field--check' : '')}>
              <span className="form-label">{f.name}</span>
              {formField(f, values[f.id], (v) => set(f.id, v))}
            </label>
          ))}
        </div>
        <div className="form-actions">
          <button className="btn-sm primary form-submit" disabled={busy || !title.trim()} onClick={() => void submit()}>
            <Send size={14} /> {view.formSubmit?.trim() || t('Submit')}
          </button>
        </div>
      </div>
    </div>
  );
}

export function formField(def: PropDef, value: unknown, onChange: (v: unknown) => void) {
  switch (def.type) {
    case 'number':
      return (
        <input
          className="form-input"
          type="number"
          value={(value as number) ?? ''}
          onChange={(e) => onChange(e.target.value === '' ? null : Number(e.target.value))}
        />
      );
    case 'date':
      return <DateTimeInput form value={value} withTime={def.dateTime} onChange={onChange} />;
    case 'checkbox':
      return (
        <input
          className="form-checkbox"
          type="checkbox"
          checked={value === true}
          onChange={(e) => onChange(e.target.checked)}
        />
      );
    case 'select':
      return (
        <select className="form-input form-select" value={(value as string) || ''} onChange={(e) => onChange(e.target.value || null)}>
          <option value="">—</option>
          {def.options?.map((o) => (
            <option key={o.id} value={o.id}>
              {o.name}
            </option>
          ))}
        </select>
      );
    case 'multiselect': {
      const vals = idList(value);
      if (!def.options?.length) return <span className="form-hint">{t('No options defined')}</span>;
      return (
        <div className="form-chips">
          {def.options.map((o) => {
            const on = vals.includes(o.id);
            return (
              <button
                type="button"
                key={o.id}
                className={'form-chip' + (on ? ' on' : '')}
                onClick={() => onChange(on ? vals.filter((x) => x !== o.id) : [...vals, o.id])}
              >
                {o.name}
              </button>
            );
          })}
        </div>
      );
    }
    case 'text':
    case 'person':
    default:
      return (
        <input className="form-input" value={(value as string) || ''} onChange={(e) => onChange(e.target.value)} />
      );
  }
}

// ---- Filter & sort controls ----

// One date bound of a filter: either a calendar picker or a relative day such
// as today-1M. The toggle only changes how the value is ENTERED — both write
// the same Filter.value string, a YYYY-MM-DD day or a word the server
// resolves anew on every query (see resolveSmartDate in format.ts), so the
// view stays live.
function DateFilterValue({ value, onChange }: { value: string; onChange: (v: string) => void }) {
  // Exact or relative is a STICKY choice, not derived from the value: clearing
  // the field to type a new word must not fling the picker back to Exact.
  // It only initialises from the value (a stored word reopens as relative)
  // and changes on an explicit toggle click.
  const [relative, setRelative] = useState(
    () => value !== '' && !/^\d{4}-\d{2}-\d{2}$/.test(value),
  );
  // Labels are built during render, never as a module constant: a list
  // resolved once at import keeps its language for the life of the tab.
  const presets: { token: string; label: string }[] = [
    { token: 'today', label: t('Today') },
    { token: 'yesterday', label: t('Yesterday') },
    { token: 'tomorrow', label: t('Tomorrow') },
    { token: 'today-7d', label: t('7 days ago') },
    { token: 'today-30d', label: t('30 days ago') },
    { token: 'today-1M', label: t('A month ago') },
    { token: 'today-3M', label: t('3 months ago') },
    { token: 'today-1Y', label: t('A year ago') },
    { token: 'today+7d', label: t('In 7 days') },
    { token: 'today+1M', label: t('In a month') },
  ];
  const exact = !relative;
  const resolved = resolveSmartDate(value);
  const picked = presets.some((p) => p.token === value) ? value : 'custom';
  return (
    <div className="fs-date">
      <div className="fs-seg">
        <button
          type="button"
          className={exact ? 'on' : ''}
          onClick={() => {
            // Baking the word in: switching to Exact keeps the day the word
            // names today, or clears an already-empty field.
            if (relative) {
              setRelative(false);
              onChange(resolved ?? '');
            }
          }}
        >
          {t('Exact')}
        </button>
        <button
          type="button"
          className={exact ? '' : 'on'}
          onClick={() => {
            if (exact) {
              setRelative(true);
              onChange('today');
            }
          }}
        >
          {t('Relative')}
        </button>
      </div>
      {exact ? (
        <input
          className="prop-input"
          type="date"
          value={value}
          onChange={(e) => onChange(e.target.value)}
        />
      ) : (
        <>
          <select
            className="prop-select"
            value={picked}
            onChange={(e) =>
              onChange(e.target.value === 'custom' ? (picked === 'custom' ? value : 'today') : e.target.value)
            }
          >
            {presets.map((p) => (
              <option key={p.token} value={p.token}>
                {p.label}
              </option>
            ))}
            <option value="custom">{t('Custom…')}</option>
          </select>
          <input
            className="prop-input"
            type="text"
            value={value}
            placeholder="today-1M" // i18n-ok: example token, identical in every language
            onChange={(e) => onChange(e.target.value)}
          />
          {value !== '' &&
            (resolved ? (
              <div className="fs-hint">{t('Resolves to {date}', { date: formatDay(resolved) })}</div>
            ) : isReadableDay(value) ? null : (
              <div className="fs-hint">{t('Unknown relative day. Try today-1M.')}</div>
            ))}
        </>
      )}
    </div>
  );
}

/** "@me" in a person filter: whoever opens the view. Only the filter knows the
 *  marker. A cell that holds it shows the text, never the reader's own face,
 *  which would make a row look like everybody's own. */
function MeChip() {
  const me = useCurrentUser();
  const label = t('Current user');
  return (
    <span className="prop-person" title={me?.name ? `${label} (${me.name})` : label}>
      <span
        className="cp-avatar prop-person-av"
        style={{ background: me?.avatar ? 'transparent' : me?.color || nameColor(me?.name ?? '') }}
      >
        {me?.avatar ? <img src={me.avatar} alt="" /> : initials(me?.name ?? '')}
      </span>
      <span className="prop-person-name">
        {label}
        {me?.name ? <span className="fs-person-mename"> ({me.name})</span> : null}
      </span>
    </span>
  );
}

/** The people a person filter can name: Current user first, which is whoever
 *  opens the view, then the members of the workspaces this account sees. */
function PersonFilterValue({ filter, onChange }: { filter: Filter; onChange: (patch: Partial<Filter>) => void }) {
  const [members, setMembers] = useState<Member[]>([]);
  useEffect(() => {
    let alive = true;
    void loadMembers().then((m) => alive && setMembers(m));
    return () => {
      alive = false;
    };
  }, []);
  const [open, setOpen] = useState(false);
  const [query, setQuery] = useState('');
  const boxRef = useRef<HTMLDivElement>(null);

  useEffect(() => {
    if (!open) return;
    const onDown = (e: MouseEvent) => {
      if (boxRef.current && !boxRef.current.contains(e.target as Node)) {
        setOpen(false);
      }
    };
    window.addEventListener('mousedown', onDown);
    return () => window.removeEventListener('mousedown', onDown);
  }, [open]);

  const picked = filterValues(filter);
  const q = query.trim().toLowerCase();
  const filtered = members.filter((m) => m.name.toLowerCase().includes(q) || m.userId.toLowerCase().includes(q));
  const holds = (m: Member) => picked.includes(m.userId) || picked.includes(m.name);

  const toggle = (v: string) => {
    let next: string[];
    if (v === '@me') {
      next = picked.includes('@me') ? picked.filter((x) => x !== '@me') : [...picked, '@me'];
    } else {
      const m = members.find((x) => x.userId === v || x.name === v);
      if (m) {
        const on = holds(m);
        next = on ? picked.filter((x) => x !== m.userId && x !== m.name) : [...picked, m.userId];
      } else {
        next = picked.includes(v) ? picked.filter((x) => x !== v) : [...picked, v];
      }
    }
    onChange({ values: next, value: '' });
  };

  return (
    <div className="relation-value fs-person-value" ref={boxRef}>
      <button
        type="button"
        className="relation-open fs-person-btn"
        onClick={() => setOpen((v) => !v)}
      >
        {picked.length ? (
          <span className="fs-person-chips">
            {picked.map((id) => (
              id === '@me' ? <MeChip key={id} /> : <PersonChip key={id} raw={id} members={members} />
            ))}
          </span>
        ) : (
          <span className="prop-empty">{t('＋ Person')}</span>
        )}
      </button>
      {open && (
        <div className="menu relation-menu fs-person-menu">
          <input
            className="prop-input"
            autoFocus
            placeholder={t('Search or type a name…')}
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === 'Escape') {
                e.stopPropagation();
                setOpen(false);
                return;
              }
              if (e.key !== 'Enter') return;
              e.preventDefault();
              if (filtered.length === 1) toggle(filtered[0].userId);
              else if (query.trim()) toggle(query.trim());
            }}
          />
          <div className="relation-options">
            <button
              type="button"
              className={'relation-option' + (picked.includes('@me') ? ' on' : '')}
              onClick={() => toggle('@me')}
            >
              <span className="relation-check">{picked.includes('@me') ? '✓' : ''}</span>
              <MeChip />
            </button>
            {filtered.map((m) => (
              <button
                key={m.userId}
                type="button"
                className={'relation-option' + (holds(m) ? ' on' : '')}
                onClick={() => toggle(m.userId)}
              >
                <span className="relation-check">{holds(m) ? '✓' : ''}</span>
                <PersonChip raw={m.userId} members={members} />
              </button>
            ))}
            {q && !filtered.some((m) => m.name.toLowerCase() === q || m.userId.toLowerCase() === q) && q !== '@me' && (
              <button type="button" className="relation-option" onClick={() => toggle(query.trim())}>
                <span className="relation-check">{picked.includes(query.trim()) ? '✓' : ''}</span>
                <span className="prop-person">
                  <span className="prop-person-name">{t('Use “{name}”', { name: query.trim() })}</span>
                </span>
              </button>
            )}
          </div>
        </div>
      )}
    </div>
  );
}

function FilterSortControls({
  schema,
  view,
  onChange,
}: {
  schema: PropDef[];
  view: ViewDef;
  onChange: (patch: Partial<ViewDef>) => void;
}) {
  const [open, setOpen] = useState<'filter' | 'sort' | 'group' | null>(null);
  const controlsRef = useRef<HTMLDivElement>(null);
  // Titles for every relation in this schema, so a filter on one can offer
  // rows to pick instead of demanding an id. Keyed by property id; the
  // underlying fetch is cached per collection.
  const [relOptions, setRelOptions] = useState<Record<string, RelOption[]>>({});
  useEffect(() => {
    let alive = true;
    for (const p of schema) {
      const target = p.type === 'relation' ? p.relationCollection : p.type === 'backrelation' ? p.backrelationCollection : '';
      if (!target) continue;
      void loadRelationOptions(target).then((o) => {
        if (alive) setRelOptions((prev) => (prev[p.id] ? prev : { ...prev, [p.id]: o }));
      });
    }
    return () => {
      alive = false;
    };
  }, [schema]);
  // Popover position, computed against the viewport. Portaled to <body> so no
  // transformed/overflow-clipping ancestor (the scrollable mobile toolbar, the
  // page-body) can trap or hide it — the bug where the field vanished behind a
  // grey overlay on mobile.
  const [pos, setPos] = useState<React.CSSProperties | null>(null);
  useLayoutEffect(() => {
    if (!open || !controlsRef.current) {
      setPos(null);
      return;
    }
    const r = controlsRef.current.getBoundingClientRect();
    const vw = window.innerWidth;
    const vh = window.innerHeight;
    if (vw <= 640) {
      setPos({ position: 'fixed', left: 8, right: 8, bottom: 8, maxHeight: vh * 0.72 });
    } else {
      // Wider than it was: a tick list of option names and a pair of date
      // fields need the room, and the old 300 is what everything was being
      // squeezed into.
      const width = 340;
      const left = Math.max(8, Math.min(r.right - width, vw - width - 8));
      setPos({ position: 'fixed', left, width, top: r.bottom + 6, maxHeight: vh - r.bottom - 24 });
    }
  }, [open]);
  const filters = view.filters ?? [];
  const sort = view.sort ?? null;
  const propName = (id: string) => schema.find((p) => p.id === id)?.name ?? id;

  const valuesFor = (propId: string): { value: string; label: string }[] => {
    const prop = schema.find((p) => p.id === propId);
    if (!prop) return [];
    if (prop.type === 'select' || prop.type === 'multiselect') {
      return (prop.options ?? []).map((o) => ({ value: o.id, label: o.name }));
    }
    if (prop.type === 'checkbox') {
      return [
        { value: 'true', label: t('Checked') },
        { value: 'false', label: t('Unchecked') },
      ];
    }
    // A relation stores page ids. Offering a free-text box here meant filtering
    // "System is salt.md" required typing a 32-character id nobody can see —
    // the property was filterable in theory and unusable in practice.
    if (prop.type === 'relation' || prop.type === 'backrelation') {
      return (relOptions[propId] ?? []).map((o) => ({
        value: o.id,
        label: o.title || t('Untitled'),
      }));
    }
    return [];
  };

  // Operators offered per property type. Built during render, never as a module
  // constant: a list of labels resolved once at import keeps its language for
  // the life of the tab. These read `is` / `is not` in a German interface for
  // exactly that reason — they were plain strings, which the checks cannot see
  // inside an object literal.
  const opsFor = (propId: string): { value: FilterOp; label: string }[] => {
    const prop = schema.find((p) => p.id === propId);
    const ty = prop?.type;
    const many = takesSeveral(propId);
    const base: { value: FilterOp; label: string }[] = [
      { value: 'is', label: many ? t('is any of') : t('is') },
      { value: 'is_not', label: many ? t('is none of') : t('is not') },
    ];
    if (ty === 'number' || ty === 'rollup' || ty === 'formula') {
      base.push(
        { value: 'gt', label: t('greater than') },
        { value: 'lt', label: t('less than') },
        { value: 'between', label: t('between') },
      );
    } else if (ty === 'date') {
      base.push(
        { value: 'gt', label: t('after') },
        { value: 'lt', label: t('before') },
        { value: 'between', label: t('between') },
      );
    } else if (ty === 'text' || ty === 'person' || ty === undefined) {
      base.push({ value: 'contains', label: t('contains') });
    }
    base.push({ value: 'is_empty', label: t('is empty') }, { value: 'is_not_empty', label: t('is not empty') });
    return base;
  };

  const hasValueInput = (op: FilterOp | undefined) => op !== 'is_empty' && op !== 'is_not_empty';

  /** Which properties can be asked about with SEVERAL values at once. Only the
   *  ones whose values come from a fixed list — a free-text box has nothing to
   *  tick, and a date uses a range instead. */
  function takesSeveral(propId: string): boolean {
    const ty = schema.find((p) => p.id === propId)?.type;
    return (
      ty === 'select' || ty === 'multiselect' || ty === 'relation' || ty === 'backrelation' || ty === 'person'
    );
  }

  return (
    <div className="fs-controls" ref={controlsRef}>
      <button
        className={'btn-sm' + (filters.length ? ' active' : '')}
        onClick={() => setOpen(open === 'filter' ? null : 'filter')}
      >
        <FilterIcon size={14} /> {t('Filter')}{filters.length ? ` (${filters.length})` : ''}
      </button>
      <button
        className={'btn-sm' + (sort ? ' active' : '')}
        onClick={() => setOpen(open === 'sort' ? null : 'sort')}
      >
        <ArrowUpDown size={14} /> {t('Sort')}
      </button>
      {/* Only a board has columns to group into. The setting existed before
          this button did — it just took whatever select property came first,
          which is why nobody could put their tasks into one column per
          project. */}
      {view.type === 'board' && (
        <button
          className={'btn-sm' + (view.groupBy ? ' active' : '')}
          onClick={() => setOpen(open === 'group' ? null : 'group')}
        >
          <Columns3 size={14} /> {t('Group')}
        </button>
      )}

      {open && pos && (
        <Portal>
          <div className="fs-backdrop" onClick={() => setOpen(null)} />
          <div className="fs-popover" style={pos}>
            {open === 'filter' && (
              <>
          {filters.map((f, i) => {
            const op = f.op ?? (f.value === '' ? 'is_not_empty' : 'is');
            const options = valuesFor(f.property);
            const patch = (u: Partial<Filter>) => {
              const next = filters.slice();
              next[i] = { ...f, ...u };
              onChange({ filters: next });
            };
            // Keyed by what the condition IS, not where it sits: keying by
            // index moved the Exact/Relative toggle's sticky state onto the
            // wrong row when a filter above was removed. The occurrence count
            // keeps two conditions on the same property apart.
            const occurrence = filters
              .slice(0, i)
              .filter((g) => g.property === f.property && (g.op ?? '') === (f.op ?? '')).length;
            const rowKey = `${f.property}::${f.op ?? ''}::${occurrence}`;
            const propType = schema.find((p) => p.id === f.property)?.type;
            const isDate = propType === 'date';
            const isPerson = propType === 'person';
            const picked = filterValues(f);
            const several = takesSeveral(f.property) && (op === 'is' || op === 'is_not');
            // A tick list writes `values`, everything else writes `value` — the
            // two never travel together, so switching between them clears the
            // other rather than leaving a stale condition behind.
            const toggleValue = (v: string) => {
              const next = picked.includes(v) ? picked.filter((x) => x !== v) : [...picked, v];
              patch({ values: next, value: '' });
            };
            return (
              <div key={rowKey} className="fs-filter">
                <div className="fs-filter-head">
                  <span className="fs-label">{propName(f.property)}</span>
                  <select
                    className="prop-select fs-op"
                    value={op}
                    onChange={(e) => {
                      const nextOp = e.target.value as FilterOp;
                      // Changing the operator keeps what still applies and drops
                      // what does not: a range's second date is meaningless under
                      // "after", a tick list under "contains".
                      patch({
                        op: nextOp,
                        value: hasValueInput(nextOp) ? f.value : '',
                        values: takesSeveral(f.property) && (nextOp === 'is' || nextOp === 'is_not') ? f.values : undefined,
                        value2: nextOp === 'between' ? f.value2 : undefined,
                      });
                    }}
                  >
                    {opsFor(f.property).map((o) => (
                      <option key={o.value} value={o.value}>
                        {o.label}
                      </option>
                    ))}
                  </select>
                  <button
                    className="icon-btn danger fs-remove"
                    title={t('Remove filter')}
                    onClick={() => onChange({ filters: filters.filter((_, j) => j !== i) })}
                  >
                    ✕
                  </button>
                </div>
                {hasValueInput(op) && (
                  <div className="fs-filter-value">
                    {isPerson && (op === 'is' || op === 'is_not') ? (
                      <PersonFilterValue filter={f} onChange={patch} />
                    ) : several && options.length > 0 ? (
                      <div className="fs-checks">
                        {options.map((o) => (
                          <label key={o.value} className={'fs-check' + (picked.includes(o.value) ? ' on' : '')}>
                            <input
                              type="checkbox"
                              checked={picked.includes(o.value)}
                              onChange={() => toggleValue(o.value)}
                            />
                            {o.label}
                          </label>
                        ))}
                      </div>
                    ) : op === 'between' ? (
                      isDate ? (
                        <div className="fs-range">
                          <DateFilterValue value={f.value} onChange={(v) => patch({ value: v })} />
                          <span className="fs-range-sep">–</span>
                          <DateFilterValue value={f.value2 ?? ''} onChange={(v) => patch({ value2: v })} />
                        </div>
                      ) : (
                        <div className="fs-range">
                          <input
                            className="prop-input"
                            type="number"
                            value={f.value}
                            onChange={(e) => patch({ value: e.target.value })}
                          />
                          <span className="fs-range-sep">–</span>
                          <input
                            className="prop-input"
                            type="number"
                            value={f.value2 ?? ''}
                            onChange={(e) => patch({ value2: e.target.value })}
                          />
                        </div>
                      )
                    ) : options.length > 0 ? (
                      <select
                        className="prop-select"
                        value={f.value}
                        onChange={(e) => patch({ value: e.target.value, values: undefined })}
                      >
                        <option value="">—</option>
                        {options.map((o) => (
                          <option key={o.value} value={o.value}>
                            {o.label}
                          </option>
                        ))}
                      </select>
                    ) : isDate ? (
                      <DateFilterValue value={f.value} onChange={(v) => patch({ value: v, values: undefined })} />
                    ) : (
                      <input
                        className="prop-input"
                        type={propType === 'number' ? 'number' : 'text'}
                        value={f.value}
                        placeholder={t('value')}
                        onChange={(e) => patch({ value: e.target.value, values: undefined })}
                      />
                    )}
                  </div>
                )}
                {/* One hint at a time: a date field that is not a day yet
                    already says so itself (see DateFilterValue). */}
                {!filterIsArmed(f, isDate) &&
                  !(isDate && [f.value ?? '', ...(op === 'between' ? [f.value2 ?? ''] : [])].some((v) => v !== '' && !isReadableDay(v))) && (
                    <div className="fs-hint">{t('Not filtering yet. Pick a value.')}</div>
                  )}
              </div>
            );
          })}
          <select
            className="prop-select fs-add"
            value=""
            onChange={(e) => {
              if (!e.target.value) return;
              onChange({ filters: [...filters, { property: e.target.value, op: 'is', value: '' }] });
            }}
          >
            <option value="">{t('+ Add filter…')}</option>
            {schema.map((p) => (
              <option key={p.id} value={p.id}>
                {p.name}
              </option>
            ))}
          </select>
              </>
            )}
            {open === 'sort' && (
              <>
          <div className="fs-row">
            <select
              className="prop-select"
              value={sort?.property ?? ''}
              onChange={(e) =>
                onChange({
                  sort: e.target.value ? { property: e.target.value, dir: sort?.dir ?? 'asc' } : null,
                })
              }
            >
              <option value="">{t('No sort')}</option>
              {schema.map((p) => (
                <option key={p.id} value={p.id}>
                  {p.name}
                </option>
              ))}
            </select>
            {sort && (
              <select
                className="prop-select"
                value={sort.dir}
                onChange={(e) =>
                  onChange({ sort: { ...sort, dir: e.target.value as Sort['dir'] } })
                }
              >
                <option value="asc">{t('Ascending')}</option>
                <option value="desc">{t('Descending')}</option>
              </select>
            )}
          </div>
              </>
            )}
            {open === 'group' && (
              <div className="fs-row">
                <select
                  className="prop-select"
                  value={view.groupBy ?? ''}
                  onChange={(e) => onChange({ groupBy: e.target.value })}
                >
                  {/* A relation belongs here as much as a select does: "one
                      column per system" is the same question as "one column per
                      status", just answered by another database. */}
                  {schema
                    .filter(
                      (p) =>
                        p.type === 'select' || p.type === 'multiselect' || p.type === 'relation',
                    )
                    .map((p) => (
                      <option key={p.id} value={p.id}>
                        {p.name}
                      </option>
                    ))}
                </select>
              </div>
            )}
          </div>
        </Portal>
      )}
    </div>
  );
}

// ---- Board (Kanban) ----

// What a board card shows, in fixed zones (W126, see cardLayout.ts). The old
// version rendered every property in schema order, so the card grew with the
// schema instead of with what matters — two unlabelled dates, a bare number,
// the same colleague once per person field, and four lines of address and
// phone that nobody reads on a card.
//
// Nothing here hides a field by cleverness: the order is fixed and the tail
// is counted, not dropped — "+3" opens in place and names what it holds.
function BoardCardProps({
  schema,
  row,
  groupBy,
  expanded,
  onToggleExpand,
  onSetProp,
  onSetOptions,
}: {
  schema: PropDef[];
  row: Row;
  groupBy: string;
  expanded: boolean;
  onToggleExpand: () => void;
  onSetProp: (rowId: string, propId: string, value: unknown) => void;
  onSetOptions: (propId: string, options: PropOption[]) => void;
}) {
  const defs = schema.filter((p) => p.id !== groupBy);
  const filled = defs.filter((p) => !isBlank(row.props[p.id]));
  const plan = planCard(filled, (p) => ({ def: p, value: row.props[p.id] }));

  // Empty select fields stay reachable: they are invisible until the card is
  // hovered, so a status can be set without opening the card — but they never
  // put "— — —" under every title.
  const emptySelects = defs.filter(
    (p) => (p.type === 'select' || p.type === 'multiselect') && isBlank(row.props[p.id]),
  );

  const factRow = (p: PropDef) => {
    // A checkbox or a checklist is something you tick, not something you read:
    // it stays live in the compact row, where every other fact is display only
    // — a disabled checkbox on a card reads as a broken one.
    const tickable = p.type === 'checkbox' || p.type === 'checklist';
    return (
      <span
        key={p.id}
        className="card-fact"
        /* A tick is a tick. The card's own click opens the row, so without
           this the tick and the open happen together. Only the tickable facts
           claim the click — pressing any other one still opens the card. */
        onClick={tickable ? (e) => e.stopPropagation() : undefined}
      >
        {needsLabel(p, plan.facts.length) && <span className="card-fact-label">{p.name}</span>}
        <PropertyValue
          def={p}
          value={row.props[p.id]}
          readOnly={!tickable}
          compact
          onChange={(nv) => onSetProp(row.id, p.id, nv)}
        />
      </span>
    );
  };

  const contactIcon = (p: PropDef) => {
    const kind = contactKind(p, row.props[p.id]);
    const value = String(row.props[p.id] ?? '');
    const Icon = kind === 'mail' ? Mail : kind === 'phone' ? Phone : kind === 'address' ? MapPin : Link2;
    return (
      <span key={p.id} className="card-contact" title={`${p.name}: ${value}`}>
        <Icon size={13} />
      </span>
    );
  };

  return (
    <div className="board-card-props">
      {(plan.chips.length > 0 || emptySelects.length > 0) && (
        <div className="card-chips">
          {[...plan.chips, ...emptySelects].map((p) => (
            <div
              key={p.id}
              className={'card-prop-edit' + (isBlank(row.props[p.id]) ? ' is-empty' : '')}
              onClick={(e) => e.stopPropagation()}
            >
              <PropertyValue
                def={p}
                value={row.props[p.id]}
                onChange={(nv) => onSetProp(row.id, p.id, nv)}
                onOptionsChange={(opts) => onSetOptions(p.id, opts)}
              />
            </div>
          ))}
        </div>
      )}
      {plan.facts.length > 0 && <div className="card-facts">{plan.facts.map(factRow)}</div>}
      {plan.notes.map((p) => (
        <p key={p.id} className="card-note">
          {String(row.props[p.id])}
        </p>
      ))}
      {(plan.contacts.length > 0 || plan.overflow.length > 0) && (
        <div className="card-footline">
          {plan.contacts.map(contactIcon)}
          {plan.overflow.length > 0 && (
            <button
              className="card-more"
              title={plan.overflow.map((p) => p.name).join(', ')}
              onClick={(e) => {
                e.stopPropagation();
                onToggleExpand();
              }}
            >
              {expanded ? t('less') : t('+{n} more', { n: String(plan.overflow.length) })}
            </button>
          )}
        </div>
      )}
      {expanded && plan.overflow.length > 0 && (
        <div className="card-facts card-overflow">
          {plan.overflow.map((p) =>
            zoneOf(p, row.props[p.id]) === 'fact' ? (
              factRow(p)
            ) : (
              <span key={p.id} className="card-fact">
                <span className="card-fact-label">{p.name}</span>
                <span className="card-fact-text">{String(row.props[p.id])}</span>
              </span>
            ),
          )}
        </div>
      )}
    </div>
  );
}

function BoardView({
  rows,
  schema,
  allProps,
  groupBy,
  tagColors,
  commentCounts,
  onNavigate,
  onOpenInNewTab,
  onSetProp,
  onSetOptions,
  onDrop,
  canDropOnCollection,
  onDropOnCollection,
  onTrashRow,
  onAddInColumn,
  inEditor,
}: {
  rows: Row[];
  /** What the cards show: the view's visible properties. */
  schema: PropDef[];
  /** Every property, hidden ones included. The board looks its grouping
      property up here: hiding it in a view takes it off the cards, where it
      repeats the column heading anyway, and used to take the whole board with
      it, which then asked for a select property to be created (#112). */
  allProps: PropDef[];
  groupBy: string;
  tagColors: Record<string, string>;
  commentCounts: Record<string, number>;
  onNavigate: (id: string) => void;
  onOpenInNewTab?: (id: string) => void;
  onSetProp: (rowId: string, propId: string, value: unknown) => void;
  onSetOptions: (propId: string, options: PropOption[]) => void;
  onDrop: (rowId: string, groupBy: string, optId: string) => void;
  canDropOnCollection: (rowId: string, collectionId: string) => boolean;
  onDropOnCollection: (rowId: string, collectionId: string) => void;
  /** Embedded in a document, where the editor would otherwise keep the focus. */
  inEditor: boolean;
  onTrashRow: (id: string, title: string) => Promise<void>;
  onAddInColumn: (groupBy: string, optId: string) => void;
}) {
  // Keyed by "columnId:rowId" so a card that appears in multiple columns
  // (multiselect grouping) opens only the tapped copy's menu.
  const [moveMenu, setMoveMenu] = useState<string | null>(null);
  // Cards whose overflow ("+3") the reader opened. Kept here rather than per
  // card so it survives a re-render, and forgotten on leaving the view — an
  // opened card is a glance, not a setting.
  const [openCards, setOpenCards] = useState<Set<string>>(new Set());
  // Dragging by pointer rather than the jerky native drag (see boardDrag).
  const { drag, armedRow, startDrag, consumeClick } = useBoardDrag(
    (rowId, toCol) => onDrop(rowId, groupBy, toCol),
    canDropOnCollection,
    onDropOnCollection,
  );
  // When grouping by a relation, the columns are the rows of the target
  // collection. Loaded through the same cache the relation cells use, so the
  // column heading and the cell always say the same thing.
  const [relColumns, setRelColumns] = useState<RelOption[]>([]);
  const groupTarget =
    allProps.find((p) => p.id === groupBy)?.type === 'relation'
      ? (allProps.find((p) => p.id === groupBy)?.relationCollection ?? '')
      : '';
  useEffect(() => {
    if (!groupTarget) {
      setRelColumns([]);
      return;
    }
    let alive = true;
    void loadRelationOptions(groupTarget).then((o) => alive && setRelColumns(o));
    return () => {
      alive = false;
    };
  }, [groupTarget]);
  useEffect(() => {
    if (!moveMenu) return;
    const onDown = (e: MouseEvent) => {
      if (!(e.target as Element).closest?.('.card-move')) setMoveMenu(null);
    };
    document.addEventListener('pointerdown', onDown);
    return () => document.removeEventListener('pointerdown', onDown);
  }, [moveMenu]);
  const prop = allProps.find((p) => p.id === groupBy);
  if (!prop || (prop.type !== 'select' && prop.type !== 'multiselect' && prop.type !== 'relation')) {
    return (
      <div className="board-empty">
        {t('This board needs a {type} property to group by. Open ⚙ Properties to add one.', { type: t('Select') })}
      </div>
    );
  }
  // Grouping by a relation turns the related rows into the columns: one column
  // per system, per customer, per whatever the rows point at. The rest of the
  // board does not need to know the difference — the ids are ids, and a
  // relation value is an array exactly like a multiselect's.
  const options: PropOption[] =
    prop.type === 'relation'
      ? relColumns.map((o) => ({ id: o.id, name: o.title || t('Untitled'), color: '#999' }))
      : (prop.options ?? []);
  const optionIds = new Set(options.map((o) => o.id));
  // The catch-all column was built by gluing "No " onto the property name, so
  // it stayed English in every language. It shows on every board.
  const columns = [...options, { id: UNSET, name: t('No {name}', { name: prop.name }), color: '#999' }];

  // A row whose value references a removed option would otherwise vanish from
  // every column; the UNSET column catches those so no card is lost.
  const isUngrouped = (v: unknown) => {
    if (v === undefined || v === '' || v === null) return true;
    if (Array.isArray(v)) return v.length === 0 || !v.some((x) => optionIds.has(x as string));
    return !optionIds.has(v as string);
  };

  const rowsFor = (optId: string) =>
    rows.filter((r) => {
      const v = r.props[groupBy];
      if (optId === UNSET) return isUngrouped(v);
      if (Array.isArray(v)) return v.includes(optId);
      return v === optId;
    });

  return (
    <div
      className={'board' + (drag ? ' is-dragging' : '')}
      tabIndex={-1}
      onPointerDownCapture={inEditor ? (e) => {
        // An embedded board lives inside an editor. Clicking its non-editable
        // surface must move focus out of that editor so undo belongs here.
        // Only there: a cancelled press sends no mousedown, which would stop
        // text selection on a board that is a page of its own. React passes
        // presses inside portals (a card's pickers) through here as well;
        // those are not on the board and keep their own focus.
        const target = e.target as Element;
        if (!e.currentTarget.contains(target)) return;
        if (!isTypingTarget(target) && !target.closest('button, a, input, select, textarea, label')) {
          if (e.pointerType === 'mouse') e.preventDefault();
          e.currentTarget.focus({ preventScroll: true });
        }
      } : undefined}
    >
      {columns.map((col) => (
        <div
          key={col.id}
          data-col={col.id}
          className={
            'board-col' +
            // Highlight the target column but not the source column — putting it
            // back there is not a change.
            (drag && drag.over === col.id && drag.fromCol !== col.id ? ' drag-over' : '')
          }
          // The column carries the colour of ITS option (choosable in the
          // properties dialog since W94) — the tint used to come from a
          // position-based rainbow nobody could influence.
          style={col.id !== UNSET ? ({ '--col-c': col.color } as React.CSSProperties) : undefined}
        >
          <div className="board-col-head">
            <span className="board-col-head-left">
              <span className="board-chip" style={{ background: col.color + '33', color: col.color }}>
                {col.name}
              </span>
              <span className="board-count">{rowsFor(col.id).length}</span>
            </span>
            <button className="board-add" title={t('New')} onClick={() => onAddInColumn(groupBy, col.id)}>
              <Plus size={14} />
            </button>
          </div>
          <div className="board-cards">
            {rowsFor(col.id).map((r) => (
              <div
                key={r.id}
                className={
                  'board-card' +
                  (drag?.rowId === r.id && drag.fromCol === col.id ? ' is-dragging' : '') +
                  (armedRow === r.id ? ' is-armed' : '')
                }
                onPointerDown={(e) => startDrag(e, r.id, col.id, r.title || t('Untitled'))}
                onClick={(e) => {
                  // Do NOT open after a drag — otherwise every move jumps
                  // straight into the card.
                  if (consumeClick()) return;
                  openCollectionRow(e, r.id, { onNavigate, onOpenInNewTab });
                }}
                onAuxClick={(e) => openPageAux(e, r.id, { onNavigate, onOpenInNewTab })}
                // Right-click opens the card's own menu, the same one behind
                // the ⋯. On a board the card IS the object in front of you, and
                // aiming at a small mark in its corner to reach "open" or
                // "trash" is the slow way round.
                onContextMenu={(e) => {
                  e.preventDefault();
                  setMoveMenu(`${col.id}:${r.id}`);
                }}
              >
                <div className="board-card-top">
                  <div className="board-card-title">
                    {r.icon && <span className="inline-icon"><PageIcon icon={r.icon} size={14} /> </span>}
                    {r.title || t('Untitled')}
                  </div>
                  {/* OUTSIDE the title: it clamps to four lines, and anything
                      inside a clamped box is part of the text flow — the mark
                      landed between the words, wherever they happened to end.
                      One stack in the corner instead, agent at the FRONT: the
                      people are who it belongs to, the agent is who is touching
                      it right now, and right-now belongs on top. */}
                  <div className="card-marks">
                    <AgentDot pageId={r.id} />
                    {/* Who is on this card — one stack of faces, deduped
                        across all person fields (W126). */}
                    <PersonStack
                      values={schema
                        .filter((p) => p.type === 'person' && p.id !== groupBy)
                        .flatMap((p) => {
                          const v = r.props[p.id];
                          return Array.isArray(v) ? v.map(String) : [String(v ?? '')];
                        })}
                    />
                  </div>
                  {/* On a board the CARD is the object you have in front of
                      you, and for a long time the only thing this could do was
                      send it to another column — you could not open it from
                      here and you certainly could not throw it away. Touch
                      devices also cannot HTML5-drag, so the column list has to
                      stay whatever else joins it. */}
                  <div className="card-move" onClick={(e) => e.stopPropagation()}>
                    <button
                      className="card-move-btn"
                      title={t('More')}
                      onClick={() =>
                        setMoveMenu(moveMenu === `${col.id}:${r.id}` ? null : `${col.id}:${r.id}`)
                      }
                    >
                      ⋯
                    </button>
                    {moveMenu === `${col.id}:${r.id}` && (
                      <div className="menu card-move-menu">
                        <button
                          onClick={() => {
                            setMoveMenu(null);
                            openCollectionRow({}, r.id, { onNavigate, onOpenInNewTab });
                          }}
                        >
                          <SquareArrowOutUpRight size={15} /> {t('Open')}
                        </button>
                        {/* The visible way to a second tab, as in the sidebar's
                            row menu: ⌘-click and middle-click work too, but a
                            menu that stays silent about them leaves most people
                            without a way to ask. */}
                        <button
                          onClick={() => {
                            setMoveMenu(null);
                            (onOpenInNewTab ?? onNavigate)(r.id);
                          }}
                        >
                          <ExternalLink size={15} /> {t('Open in new tab')}
                        </button>
                        {columns.filter((c) => !rowsFor(c.id).some((x) => x.id === r.id)).length > 0 && (
                          <div className="menu-label">{t('Move to')}</div>
                        )}
                        {columns
                          .filter((c) => !rowsFor(c.id).some((x) => x.id === r.id))
                          .map((c) => (
                            <button
                              key={c.id}
                              onClick={() => {
                                setMoveMenu(null);
                                onDrop(r.id, groupBy, c.id);
                              }}
                            >
                              <CornerUpRight size={15} /> {c.name}
                            </button>
                          ))}
                        <button
                          className="danger"
                          onClick={() => {
                            setMoveMenu(null);
                            void onTrashRow(r.id, r.title);
                          }}
                        >
                          <Trash2 size={15} /> {t('Move to trash')}
                        </button>
                      </div>
                    )}
                  </div>
                </div>
                {!!r.tags?.length && (
                  <div className="db-row-tags card-tags">
                    {r.tags.map((t) => (
                      <span key={t} className={'row-tag ' + tagColorClass(t, tagColors)}>#{t}</span>
                    ))}
                  </div>
                )}
                {!!commentCounts[r.id] && (
                  <div className="card-comments" title={commentCounts[r.id] + t(' open comments')}>
                    <MessageSquare size={11} /> {commentCounts[r.id]}
                  </div>
                )}
                <BoardCardProps
                  schema={schema}
                  row={r}
                  groupBy={groupBy}
                  expanded={openCards.has(r.id)}
                  onToggleExpand={() =>
                    setOpenCards((prev) => {
                      const next = new Set(prev);
                      if (next.has(r.id)) next.delete(r.id);
                      else next.add(r.id);
                      return next;
                    })
                  }
                  onSetProp={onSetProp}
                  onSetOptions={onSetOptions}
                />
              </div>
            ))}
          </div>
        </div>
      ))}

      {/* The floating card follows the pointer. The last child, with
          position:fixed so it sits above everything; pointer-events:none so it
          does not disturb hit testing underneath. */}
      {drag && drag.title && (
        <div
          className="board-drag-ghost"
          style={{ width: drag.width, left: drag.x - drag.dx, top: drag.y - drag.dy }}
        >
          {drag.title}
        </div>
      )}
    </div>
  );
}

// ---- Table ----

/** A column heading with the grip that resizes it.
 *
 *  The grip hangs off an inner BLOCK, not off the <th> itself. In a table with
 *  border-collapse: collapse the cell does not act as a containing block a
 *  browser will hit-test against: the handle painted in exactly the right place,
 *  the pointer went to the <th> underneath, and dragging did nothing at all
 *  while looking entirely correct. */
function ColHead({
  label,
  onResize,
  onReset,
}: {
  label: string;
  onResize: (e: React.PointerEvent<HTMLSpanElement>) => void;
  onReset: () => void;
}) {
  return (
    <span className="th-inner">
      {label}
      <span
        className="col-resize"
        title={t('Drag to resize, double-click to fit the content')}
        onPointerDown={onResize}
        onDoubleClick={onReset}
      />
    </span>
  );
}

/** The name column's key in colWidths — the title is not a property, so it has
 *  no id of its own. Nothing the interface generates can collide with it: prop
 *  ids are slugged to [a-z0-9-] (see SchemaEditor). An agent writing a schema
 *  over MCP could pick this exact string, since safePropID does allow '_', and
 *  then the two columns would share one width. Cosmetic, and not worth a
 *  guard that would have to be kept in step on both sides. */
const TITLE_COL = '__title';

function TableView({
  rows,
  schema,
  emptyLabel,
  tagColors,
  subItemProp,
  colWidths,
  onSetColWidths,
  onNavigate,
  onOpenInNewTab,
  onSetProp,
  onSetOptions,
}: {
  rows: Row[];
  schema: PropDef[];
  emptyLabel: string;
  tagColors: Record<string, string>;
  subItemProp?: string;
  colWidths?: Record<string, number>;
  onSetColWidths: (next: Record<string, number>) => void;
  onNavigate: (id: string) => void;
  onOpenInNewTab?: (id: string) => void;
  onSetProp: (rowId: string, propId: string, value: unknown) => void;
  onSetOptions: (propId: string, options: PropOption[]) => void;
}) {
  const [collapsed, setCollapsed] = useState<Set<string>>(new Set());
  // The width being dragged right now. Kept out of the stored widths so the
  // drag is local and instant: writing to the view on every pointermove would
  // put one request per pixel on the wire and re-render the whole table.
  const [drag, setDrag] = useState<{ key: string; px: number } | null>(null);

  const widthOf = (key: string) =>
    drag?.key === key ? drag.px : colWidths?.[key];

  // A dragged column is pinned: width alone is a suggestion under auto layout,
  // so the three together are what actually hold it.
  const colStyle = (key: string): React.CSSProperties | undefined => {
    const px = widthOf(key);
    return px ? { width: px, minWidth: px, maxWidth: px } : undefined;
  };

  const startResize = (key: string) => (e: React.PointerEvent<HTMLSpanElement>) => {
    e.stopPropagation();
    // Deliberately NOT preventDefault: doing that on a pointerdown cancels the
    // compatibility mouse events behind it, dblclick included — and the
    // double-click that gives a column back to its content silently stopped
    // happening. Text selection is held off with a body class instead.
    const th = e.currentTarget.closest('th');
    const from = th ? th.getBoundingClientRect().width : 160;
    const x0 = e.clientX;
    const widthAt = (clientX: number) => Math.max(64, Math.round(from + clientX - x0));
    document.body.classList.add('is-col-resizing');
    const move = (ev: PointerEvent) => setDrag({ key, px: widthAt(ev.clientX) });
    const stop = () => {
      document.removeEventListener('pointermove', move);
      document.removeEventListener('pointerup', up);
      document.removeEventListener('pointercancel', stop);
      document.body.classList.remove('is-col-resizing');
      setDrag(null);
    };
    const up = (ev: PointerEvent) => {
      stop();
      const px = widthAt(ev.clientX);
      // A click that moved nothing is not a resize. Without this the two clicks
      // of a double-click each stored the unchanged width first, and the reset
      // behind them had to undo two writes nobody asked for.
      if (px !== colWidths?.[key] && !(px === Math.round(from) && !colWidths?.[key])) {
        onSetColWidths({ ...(colWidths ?? {}), [key]: px });
      }
    };
    document.addEventListener('pointermove', move);
    document.addEventListener('pointerup', up);
    // A touch the browser takes over for scrolling ends in pointercancel, not
    // pointerup. Without this the body kept is-col-resizing, and no text could
    // be selected anywhere until a reload.
    document.addEventListener('pointercancel', stop);
  };

  // Double-click gives a column back to the content: the entry is REMOVED
  // rather than set to some computed number, so it goes on adapting as rows
  // change instead of freezing at whatever it happened to be that day.
  const resetCol = (key: string) => () => {
    if (!colWidths?.[key]) return;
    const next = { ...colWidths };
    delete next[key];
    onSetColWidths(next);
  };
  const toggleTree = (id: string) =>
    setCollapsed((prev) => {
      const next = new Set(prev);
      next.has(id) ? next.delete(id) : next.add(id);
      return next;
    });

  // When a sub-item (self-relation) prop is active, flatten the rows into a
  // DFS-ordered list carrying each row's tree depth + whether it has children,
  // honouring collapse state. Otherwise every row is a depth-0 leaf. A visited
  // set per branch prevents an accidental relation cycle from looping forever.
  const rowById = new Map(rows.map((r) => [r.id, r]));
  const childIdsOf = (r: Row): string[] =>
    subItemProp && Array.isArray(r.props[subItemProp])
      ? (r.props[subItemProp] as string[]).filter((cid) => rowById.has(cid))
      : [];
  const ordered: { row: Row; depth: number; hasKids: boolean }[] = [];
  if (subItemProp) {
    const childSet = new Set<string>();
    for (const r of rows) for (const cid of childIdsOf(r)) childSet.add(cid);
    const roots = rows.filter((r) => !childSet.has(r.id));
    const visit = (r: Row, depth: number, seen: Set<string>) => {
      const kids = childIdsOf(r);
      ordered.push({ row: r, depth, hasKids: kids.length > 0 });
      if (kids.length && !collapsed.has(r.id)) {
        for (const cid of kids) {
          if (!seen.has(cid)) visit(rowById.get(cid)!, depth + 1, new Set([...seen, r.id]));
        }
      }
    };
    for (const r of roots) visit(r, 0, new Set([r.id]));
  } else {
    for (const r of rows) ordered.push({ row: r, depth: 0, hasKids: false });
  }

  // Per-column footer aggregate: numeric columns (number/rollup/formula) show a
  // sum, everything else a count of filled cells — a lightweight Notion-style
  // calc row so a table gives totals at a glance.
  const footer = (p: PropDef): string => {
    const isNumeric = p.type === 'number' || p.type === 'rollup' || p.type === 'formula';
    if (isNumeric) {
      let sum = 0;
      let any = false;
      for (const r of rows) {
        const n = Number(r.props[p.id]);
        if (r.props[p.id] != null && r.props[p.id] !== '' && !Number.isNaN(n)) {
          sum += n;
          any = true;
        }
      }
      if (!any) return '';
      return 'Σ ' + String(Math.round(sum * 1e6) / 1e6);
    }
    const filled = rows.filter((r) => {
      const v = r.props[p.id];
      if (Array.isArray(v)) return v.length > 0;
      return v !== undefined && v !== '' && v !== null && v !== false;
    }).length;
    return filled ? t('{n} filled', { n: filled }) : '';
  };

  return (
    <div className="table-wrap">
      <table className="db-table">
        <thead>
          <tr>
            <th className="db-title-col" style={colStyle(TITLE_COL)}>
              <ColHead label={t('Name')} onResize={startResize(TITLE_COL)} onReset={resetCol(TITLE_COL)} />
            </th>
            {schema.map((p) => (
              <th key={p.id} style={colStyle(p.id)}>
                <ColHead label={p.name} onResize={startResize(p.id)} onReset={resetCol(p.id)} />
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {ordered.map(({ row: r, depth, hasKids }) => (
            <tr key={r.id}>
              <td className="db-title-col" style={colStyle(TITLE_COL)}>
                <span className="db-title-inner" style={depth ? { paddingLeft: depth * 20 } : undefined}>
                  {subItemProp ? (
                    hasKids ? (
                      <button
                        className="db-tree-toggle"
                        onClick={() => toggleTree(r.id)}
                        aria-label={collapsed.has(r.id) ? t('Expand') : t('Collapse')}
                      >
                        {collapsed.has(r.id) ? '▸' : '▾'}
                      </button>
                    ) : (
                      <span className="db-tree-spacer" />
                    )
                  ) : null}
                  <button
                    className="db-title-link"
                    onClick={(e) => openCollectionRow(e, r.id, { onNavigate, onOpenInNewTab })}
                    onAuxClick={(e) => openPageAux(e, r.id, { onNavigate, onOpenInNewTab })}
                  >
                    {r.icon && <span className="inline-icon"><PageIcon icon={r.icon} size={14} /> </span>}
                    {r.title || t('Untitled')}
                  </button>
                  {/* Presence was drawn on the board card and nowhere else, so
                      anybody working in the table saw nothing at all — which is
                      most of the time. The mark belongs wherever a row is
                      listed, not only where it happens to be a card. */}
                  <AgentDot pageId={r.id} />
                </span>
                {!!r.tags?.length && (
                  <span className="db-row-tags">
                    {r.tags.map((t) => (
                      <span key={t} className={'row-tag ' + tagColorClass(t, tagColors)}>#{t}</span>
                    ))}
                  </span>
                )}
              </td>
              {schema.map((p) => (
                <td key={p.id} style={colStyle(p.id)}>
                  <PropertyValue
                    def={p}
                    value={r.props[p.id]}
                    onChange={(v) => onSetProp(r.id, p.id, v)}
                    onOptionsChange={(opts) => onSetOptions(p.id, opts)}
                    maxChips={2}
                  />
                </td>
              ))}
            </tr>
          ))}
          {rows.length === 0 && (
            <tr>
              <td colSpan={schema.length + 1} className="db-empty">
                {emptyLabel}
              </td>
            </tr>
          )}
        </tbody>
        {rows.length > 0 && (
          <tfoot>
            <tr className="db-calc-row">
              {/* German, hard-coded, in an English-first product — and every
                  check read clean. The JSX rule structurally cannot see a
                  string with an expression inside it, and one word without an
                  umlaut is below the line rule's threshold. It was found by
                  reading the code for the wiki. */}
              <td className="db-title-col db-calc-cell">
                {plural(rows.length, '{n} row', '{n} rows')}
              </td>
              {schema.map((p) => (
                <td key={p.id} className="db-calc-cell">
                  {footer(p)}
                </td>
              ))}
            </tr>
          </tfoot>
        )}
      </table>
    </div>
  );
}

// ---- Column visibility control ----

function ColumnsControl({
  schema,
  view,
  onChange,
}: {
  schema: PropDef[];
  view: ViewDef;
  onChange: (patch: Partial<ViewDef>) => void;
}) {
  const [open, setOpen] = useState(false);
  const btnRef = useRef<HTMLButtonElement>(null);
  const [pos, setPos] = useState<React.CSSProperties | null>(null);
  useLayoutEffect(() => {
    if (!open || !btnRef.current) {
      setPos(null);
      return;
    }
    const r = btnRef.current.getBoundingClientRect();
    const vw = window.innerWidth;
    const vh = window.innerHeight;
    if (vw <= 640) {
      setPos({ position: 'fixed', left: 8, right: 8, bottom: 8, maxHeight: vh * 0.72 });
    } else {
      const width = 268;
      setPos({
        position: 'fixed',
        width,
        left: Math.max(8, Math.min(r.right - width, vw - width - 8)),
        top: r.bottom + 6,
        maxHeight: vh - r.bottom - 24,
      });
    }
  }, [open]);

  const hidden = new Set(view.hidden ?? []);
  const shown = schema.filter((p) => !hidden.has(p.id));
  const hiddenProps = schema.filter((p) => hidden.has(p.id));
  const toggle = (id: string) => {
    const next = new Set(hidden);
    if (next.has(id)) next.delete(id);
    else next.add(id);
    onChange({ hidden: [...next] });
  };
  const propRow = (p: PropDef, isHidden: boolean) => (
    <button key={p.id} className="col-row" onClick={() => toggle(p.id)}>
      <span className="col-row-ic">{propTypeIcon(p.type)}</span>
      <span className="col-row-name">{p.name}</span>
      {isHidden ? <EyeOff className="col-row-eye off" size={16} /> : <Eye className="col-row-eye" size={16} />}
    </button>
  );

  return (
    <div className="fs-controls">
      <button ref={btnRef} className={'btn-sm' + (hidden.size ? ' active' : '')} onClick={() => setOpen((o) => !o)}>
        <Eye size={14} /> {t('Columns')}
        {hidden.size ? ` (${shown.length}/${schema.length})` : ''}
      </button>
      {open && pos && (
        <Portal>
          <div className="fs-backdrop" onClick={() => setOpen(false)} />
          <div className="fs-popover col-popover" style={pos}>
            <div className="col-section-head">
              <span>{t('Shown')}</span>
              {shown.length > 0 && (
                <button className="col-bulk" onClick={() => onChange({ hidden: schema.map((p) => p.id) })}>
                  {t('Hide all')}
                </button>
              )}
            </div>
            {shown.map((p) => propRow(p, false))}
            {shown.length === 0 && <div className="col-empty">{t('Nothing shown')}</div>}
            <div className="col-section-head">
              <span>{t('Hidden')}</span>
              {hiddenProps.length > 0 && (
                <button className="col-bulk" onClick={() => onChange({ hidden: [] })}>
                  {t('Show all')}
                </button>
              )}
            </div>
            {hiddenProps.map((p) => propRow(p, true))}
            {hiddenProps.length === 0 && <div className="col-empty">{t('Nothing hidden')}</div>}
          </div>
        </Portal>
      )}
    </div>
  );
}

// ---- Calendar view ----

const ymd = toDayString;

// ---- Timeline / Gantt view ----
// Rows are positioned on a horizontal day-grid by a start date property, and
// span to an optional end date (else a single-day bar). The title column is
// sticky so it stays visible while the time axis scrolls.
function TimelineView({
  rows,
  schema,
  startProp,
  endProp,
  onNavigate,
  onOpenInNewTab,
}: {
  rows: Row[];
  schema: PropDef[];
  startProp: string;
  endProp: string;
  tagColors: Record<string, string>;
  onNavigate: (id: string) => void;
  onOpenInNewTab?: (id: string) => void;
}) {
  if (!startProp || !schema.some((p) => p.id === startProp && p.type === 'date')) {
    return (
      <div className="board-empty">
        {t('This timeline needs a {type} property as its start. Open ⚙ Properties to add one.', { type: t('Date') })}
      </div>
    );
  }

  const DAY = 26; // px per day
  const LABELW = 190; // sticky title column width
  const dayNum = (iso: string) => {
    const [y, m, d] = iso.slice(0, 10).split('-').map(Number);
    return Math.floor(Date.UTC(y, m - 1, d) / 86400000);
  };

  type Item = { row: Row; start: number; end: number };
  const items: Item[] = [];
  for (const r of rows) {
    const sv = r.props[startProp];
    if (typeof sv !== 'string' || !sv) continue;
    const start = dayNum(sv);
    let end = start;
    if (endProp) {
      const ev = r.props[endProp];
      if (typeof ev === 'string' && ev) end = Math.max(start, dayNum(ev));
    }
    items.push({ row: r, start, end });
  }

  if (items.length === 0) {
    return (
      <div className="board-empty">
        {t('No entries with a date yet. Set a start date so they appear on the timeline.')}
      </div>
    );
  }

  const today = dayNum(ymd(new Date()));
  const min = Math.min(today, ...items.map((i) => i.start)) - 3;
  const max = Math.max(today, ...items.map((i) => i.end)) + 4;
  const totalDays = max - min + 1;
  const gridWidth = totalDays * DAY;

  // Month header segments across the visible range.
  const months: { label: string; left: number; width: number }[] = [];
  let cursor = min;
  while (cursor <= max) {
    const d = new Date(cursor * 86400000);
    const y = d.getUTCFullYear();
    const mo = d.getUTCMonth();
    const nextMonthDay = Math.floor(Date.UTC(y, mo + 1, 1) / 86400000);
    const segEnd = Math.min(nextMonthDay - 1, max);
    months.push({
      label: formatMonth(y, mo, 'short'),
      left: (cursor - min) * DAY,
      width: (segEnd - cursor + 1) * DAY,
    });
    cursor = nextMonthDay;
  }
  const todayLeft = (today - min) * DAY;

  return (
    <div className="timeline">
      <div className="tl-scroll">
        <div className="tl-inner" style={{ width: LABELW + gridWidth }}>
          <div className="tl-header">
            <div className="tl-corner" style={{ width: LABELW }} />
            <div className="tl-months" style={{ width: gridWidth }}>
              {months.map((m, i) => (
                <div key={i} className="tl-month" style={{ left: m.left, width: m.width }}>
                  {m.label}
                </div>
              ))}
              <div className="tl-today-tick" style={{ left: todayLeft }} title={t('Today')} />
            </div>
          </div>
          <div className="tl-body">
            {items.map(({ row, start, end }) => {
              const left = (start - min) * DAY;
              const width = Math.max(DAY - 4, (end - start + 1) * DAY - 4);
              return (
                <div key={row.id} className="tl-row">
                  <div
                    className="tl-label"
                    style={{ width: LABELW }}
                    onClick={(e) => openCollectionRow(e, row.id, { onNavigate, onOpenInNewTab })}
                    onAuxClick={(e) => openPageAux(e, row.id, { onNavigate, onOpenInNewTab })}
                    title={row.title}
                  >
                    {row.icon && (
                      <span className="inline-icon">
                        <PageIcon icon={row.icon} size={14} />
                      </span>
                    )}
                    <span className="tl-label-text">{row.title || t('Untitled')}</span>
                  </div>
                  <div className="tl-track" style={{ width: gridWidth }}>
                    <div className="tl-today-line" style={{ left: todayLeft }} />
                    <div
                      className="tl-bar"
                      style={{ left, width }}
                      onClick={(e) => openCollectionRow(e, row.id, { onNavigate, onOpenInNewTab })}
                      onAuxClick={(e) => openPageAux(e, row.id, { onNavigate, onOpenInNewTab })}
                      title={row.title}
                    >
                      <span className="tl-bar-label">{row.title || t('Untitled')}</span>
                    </div>
                  </div>
                </div>
              );
            })}
          </div>
        </div>
      </div>
    </div>
  );
}

function CalendarView({
  rows,
  schema,
  dateProp,
  tagColors,
  onNavigate,
  onOpenInNewTab,
}: {
  rows: Row[];
  schema: PropDef[];
  dateProp: string;
  tagColors: Record<string, string>;
  onNavigate: (id: string) => void;
  onOpenInNewTab?: (id: string) => void;
}) {
  const [month, setMonth] = useState(() => {
    const n = new Date();
    return new Date(n.getFullYear(), n.getMonth(), 1);
  });

  if (!dateProp || !schema.some((p) => p.id === dateProp && p.type === 'date')) {
    return (
      <div className="board-empty">
        {t('This calendar needs a {type} property. Open ⚙ Properties to add one.', { type: t('Date') })}
      </div>
    );
  }

  // Bucket rows by their YYYY-MM-DD date value.
  const byDate = new Map<string, Row[]>();
  for (const r of rows) {
    const v = r.props[dateProp];
    if (typeof v !== 'string' || !v) continue;
    const key = v.slice(0, 10);
    (byDate.get(key) ?? byDate.set(key, []).get(key)!).push(r);
  }
  // Within a day, the way a calendar app orders it: what has no time first,
  // then the rest by the clock. The sort is stable, so rows of the same time
  // keep the view's order.
  const clock = (r: Row) => {
    const v = r.props[dateProp];
    return typeof v === 'string' ? timeOf(v) : '';
  };
  for (const list of byDate.values()) {
    list.sort((a, b) => {
      const x = clock(a);
      const y = clock(b);
      return x < y ? -1 : x > y ? 1 : 0;
    });
  }

  const first = new Date(month.getFullYear(), month.getMonth(), 1);
  // Where the week starts is a property of the language, not of the code:
  // Monday across most of Europe, Sunday in the US and Japan, Saturday in much
  // of the Arab world. This used to be hardcoded to Monday.
  const startWeekday = (first.getDay() - firstWeekday() + 7) % 7;
  const daysInMonth = new Date(month.getFullYear(), month.getMonth() + 1, 0).getDate();
  const cells: (Date | null)[] = [];
  for (let i = 0; i < startWeekday; i++) cells.push(null);
  for (let d = 1; d <= daysInMonth; d++) cells.push(new Date(month.getFullYear(), month.getMonth(), d));
  while (cells.length % 7 !== 0) cells.push(null);

  const today = ymd(new Date());
  const monthLabel = formatMonth(month.getFullYear(), month.getMonth(), 'long');
  const step = (delta: number) => setMonth(new Date(month.getFullYear(), month.getMonth() + delta, 1));

  return (
    <div className="calendar">
      <div className="calendar-head">
        <button className="btn-sm" onClick={() => step(-1)} aria-label={t('Previous month')}>‹</button>
        <span className="calendar-title">{monthLabel}</span>
        <button className="btn-sm" onClick={() => step(1)} aria-label={t('Next month')}>›</button>
        <button className="btn-sm" onClick={() => setMonth(new Date(new Date().getFullYear(), new Date().getMonth(), 1))}>{t('Today')}</button>
      </div>
      <div className="calendar-grid">
        {weekdayNames().map((d) => (
          <div key={d} className="calendar-dow">{d}</div>
        ))}
        {cells.map((d, i) => {
          const key = d ? ymd(d) : '';
          const dayRows = d ? byDate.get(key) ?? [] : [];
          return (
            <div key={i} className={'calendar-cell' + (d ? '' : ' empty') + (key === today ? ' today' : '')}>
              {d && <div className="calendar-daynum">{d.getDate()}</div>}
              {dayRows.map((r) => (
                <button
                  key={r.id}
                  className="calendar-event"
                  onClick={(e) => openCollectionRow(e, r.id, { onNavigate, onOpenInNewTab })}
                  onAuxClick={(e) => openPageAux(e, r.id, { onNavigate, onOpenInNewTab })}
                  title={r.title}
                >
                  {clock(r) && (
                    <span className="cal-event-time">{formatDay(String(r.props[dateProp]), 'time')}</span>
                  )}
                  {r.icon && <span className="inline-icon"><PageIcon icon={r.icon} size={14} /> </span>}
                  {r.title || t('Untitled')}
                  {!!r.tags?.length && (
                    <span className="cal-event-tags">
                      {r.tags.map((t) => (
                        <span key={t} className={'row-tag ' + tagColorClass(t, tagColors)}>#{t}</span>
                      ))}
                    </span>
                  )}
                </button>
              ))}
            </div>
          );
        })}
      </div>
    </div>
  );
}

export type { Row, Page };
