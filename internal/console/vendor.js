import {
  Activity, ArrowRight, ArrowUp, ChartSpline, Check, Clipboard, Cpu, Database, FileCog, KeyRound,
  Layers, LockKeyhole, LogOut, Maximize2, MessageSquare, Minimize2, Monitor, Moon, Pause, Play, Plus,
  Power, RefreshCw, RotateCw, Save, Search, Server, ShieldCheck, Square, Sun, Trash2, X, createIcons,
} from 'lucide';
import { Chart, LineController, LineElement, PointElement, LinearScale, CategoryScale, Filler, Tooltip, Legend } from 'chart.js';

Chart.register(LineController, LineElement, PointElement, LinearScale, CategoryScale, Filler, Tooltip, Legend);
export { Chart };
export { createElement as icon, ChevronDown, ChevronUp, ChevronsUpDown } from 'lucide';
export { createParser } from 'eventsource-parser';
export { decodeHTMLStrict } from 'entities';
export { marked } from 'marked';

export function icons() {
  createIcons({ icons: {
    Activity, ArrowRight, ArrowUp, ChartSpline, Check, Clipboard, Cpu, Database, FileCog, KeyRound,
    Layers, LockKeyhole, LogOut, Maximize2, MessageSquare, Minimize2, Monitor, Moon, Pause, Play, Plus,
    Power, RefreshCw, RotateCw, Save, Search, Server, ShieldCheck, Square, Sun, Trash2, X,
  } });
}