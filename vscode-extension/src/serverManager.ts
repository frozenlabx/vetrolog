import * as vscode from 'vscode';
import { ChildProcess, spawn } from 'child_process';
import * as http from 'http';
import * as path from 'path';
import * as fs from 'fs';
import * as os from 'os';
import * as crypto from 'crypto';

export interface ServerStatus {
  isRunning: boolean;
  port: number;
  url: string;
  version?: string;
  error?: string;
}

/**
 * Escapes text for safe interpolation into webview HTML.
 */
export function escapeHtml(text: string): string {
  return text
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;');
}

/** How long `vetrolog --help` may run before we give up probing it. */
const HELP_PROBE_TIMEOUT_MS = 3000;
/** Max characters of recent daemon stderr kept for error reporting. */
const STDERR_TAIL_MAX = 2000;

export class ServerManager {
  private process: ChildProcess | null = null;
  private stderrTail = '';
  private outputChannel: vscode.OutputChannel;
  private currentPort = 8787;
  private sessionToken = crypto.randomBytes(16).toString('hex');
  private isStarting = false;
  private lastError: string | null = null;
  private onStatusChangeEmitter = new vscode.EventEmitter<ServerStatus>();
  public readonly onStatusChange = this.onStatusChangeEmitter.event;

  constructor() {
    this.outputChannel = vscode.window.createOutputChannel('VetroLog Daemon');
    const config = vscode.workspace.getConfiguration('vetrolog');
    this.currentPort = config.get<number>('serverPort', 8787);
  }

  public getPort(): number {
    return this.currentPort;
  }

  public getToken(): string {
    return this.sessionToken;
  }

  public getLastError(): string | null {
    return this.lastError;
  }

  public showLogs() {
    this.outputChannel.show(true);
  }

  /**
   * Builds a failure message from a summary plus the last few stderr lines.
   */
  private describeFailure(summary: string): string {
    const lines = this.stderrTail
      .split(/\r?\n/)
      .map((l) => l.trim())
      .filter(Boolean)
      .slice(-3);
    return lines.length ? `${summary}\n${lines.join('\n')}` : summary;
  }

  public getBaseUrl(): string {
    return `http://localhost:${this.currentPort}`;
  }

  /**
   * Pings the server status endpoint to see if it's already running.
   */
  public async checkHealth(port = this.currentPort): Promise<boolean> {
    return new Promise((resolve) => {
      const req = http.get(`http://localhost:${port}/api/status`, { timeout: 1500 }, (res) => {
        if (res.statusCode === 200) {
          resolve(true);
        } else {
          resolve(false);
        }
      });
      req.on('error', () => resolve(false));
      req.on('timeout', () => {
        req.destroy();
        resolve(false);
      });
    });
  }

  /**
   * Locates the VetroLog executable on the system.
   */
  public findBinary(): string | null {
    const config = vscode.workspace.getConfiguration('vetrolog');
    const customPath = config.get<string>('customBinaryPath', '').trim();
    if (customPath && fs.existsSync(customPath)) {
      return customPath;
    }

    const isWindows = process.platform === 'win32';
    const binaryName = isWindows ? 'vetrolog.exe' : 'vetrolog';

    // 1. Check workspace project build if working directly in vetrolog repo
    const workspaceFolders = vscode.workspace.workspaceFolders || [];
    for (const folder of workspaceFolders) {
      const candidates = [
        path.join(folder.uri.fsPath, 'build', 'bin', binaryName),
        path.join(folder.uri.fsPath, 'build', 'bin', 'vetrolog.app', 'Contents', 'MacOS', 'vetrolog'),
        path.join(folder.uri.fsPath, binaryName),
      ];
      for (const c of candidates) {
        if (fs.existsSync(c)) return c;
      }
    }

    // 2. Standard system install locations
    const homeDir = os.homedir();
    const standardLocations: string[] = isWindows
      ? [
          path.join(homeDir, 'go', 'bin', binaryName),
          `C:\\Program Files\\VetroLog\\${binaryName}`,
          `C:\\Program Files (x86)\\VetroLog\\${binaryName}`,
          path.join(process.env.LOCALAPPDATA || '', 'Programs', 'VetroLog', binaryName),
        ]
      : [
          '/usr/local/bin/vetrolog',
          '/opt/homebrew/bin/vetrolog',
          '/usr/bin/vetrolog',
          '/snap/bin/vetrolog',
          path.join(homeDir, '.local', 'bin', 'vetrolog'),
          path.join(homeDir, 'go', 'bin', 'vetrolog'),
          '/Applications/VetroLog.app/Contents/MacOS/vetrolog',
          path.join(homeDir, 'Applications/VetroLog.app/Contents/MacOS/vetrolog'),
        ];

    for (const loc of standardLocations) {
      if (fs.existsSync(loc)) {
        return loc;
      }
    }

    // 3. System PATH check
    const pathDirs = (process.env.PATH || '').split(path.delimiter);
    for (const p of pathDirs) {
      const fullPath = path.join(p, binaryName);
      if (fs.existsSync(fullPath)) {
        return fullPath;
      }
    }

    return null;
  }

  /**
   * Checks whether the target binary supports the --token flag.
   * If an older installed version of VetroLog is detected, we gracefully
   * omit the --token flag so the daemon starts without error.
   */
  private async checkSupportsToken(binary: string): Promise<boolean> {
    return new Promise((resolve) => {
      let settled = false;
      let output = '';
      const finish = (result: boolean) => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        resolve(result);
      };

      let proc: ChildProcess | undefined;
      // Guard against a binary that never exits on --help (e.g. opens a GUI).
      const timer = setTimeout(() => {
        this.outputChannel.appendLine('[Daemon Warning] Timed out probing binary for --token support.');
        proc?.kill();
        finish(output.includes('-token'));
      }, HELP_PROBE_TIMEOUT_MS);

      try {
        proc = spawn(binary, ['--help']);
        proc.stdout?.on('data', (d) => { output += d.toString(); });
        proc.stderr?.on('data', (d) => { output += d.toString(); });
        proc.on('close', () => finish(output.includes('-token')));
        proc.on('error', () => finish(false));
      } catch {
        finish(false);
      }
    });
  }

  /**
   * Starts the VetroLog daemon in headless web server mode.
   */
  public async startServer(): Promise<boolean> {
    if (this.isStarting) return false;
    this.isStarting = true;

    // Check if server is already running on the port
    const alreadyRunning = await this.checkHealth(this.currentPort);
    if (alreadyRunning) {
      this.outputChannel.appendLine(`[Daemon] Existing VetroLog instance detected on port ${this.currentPort}`);
      this.lastError = null;
      this.isStarting = false;
      this.notifyStatus(true);
      return true;
    }

    const binary = this.findBinary();
    if (!binary) {
      this.lastError = 'Could not find vetrolog executable binary. Please install VetroLog or specify "vetrolog.customBinaryPath" in settings.';
      this.outputChannel.appendLine(`[Daemon Error] ${this.lastError}`);
      this.isStarting = false;
      this.notifyStatus(false, this.lastError);
      return false;
    }

    this.outputChannel.appendLine(`[Daemon] Launching ${binary} on port ${this.currentPort}...`);

    const supportsToken = await this.checkSupportsToken(binary);
    if (!supportsToken) {
      this.sessionToken = '';
      this.outputChannel.appendLine('[Daemon Info] Installed VetroLog binary does not require session token. Running in standard mode.');
    } else if (!this.sessionToken) {
      this.sessionToken = crypto.randomBytes(16).toString('hex');
    }

    const args = ['--web', `--port=${this.currentPort}`, '--no-browser'];
    if (this.sessionToken) {
      args.push(`--token=${this.sessionToken}`);
    }

    this.stderrTail = '';

    try {
      const proc = spawn(binary, args, {
        detached: false,
        env: {
          ...process.env,
        },
      });
      this.process = proc;

      proc.stdout?.on('data', (data) => {
        this.outputChannel.append(`[VetroLog] ${data.toString()}`);
      });

      // The Go daemon writes ordinary log lines to stderr too, so stderr is only
      // buffered here and surfaced as an error if the process actually fails.
      proc.stderr?.on('data', (data) => {
        const text = data.toString();
        this.outputChannel.append(`[VetroLog Error] ${text}`);
        this.stderrTail = (this.stderrTail + text).slice(-STDERR_TAIL_MAX);
      });

      proc.on('close', (code, signal) => {
        this.outputChannel.appendLine(`[Daemon] Process exited with code ${code}${signal ? ` (signal ${signal})` : ''}`);
        // Exits from stopServer() are signal-driven; anything else non-zero is a failure.
        if (!signal && code !== 0) {
          this.lastError = this.describeFailure(`Daemon exited with code ${code}.`);
        }
        // A restart may already have replaced this process; leave the new one alone.
        if (this.process === proc) {
          this.process = null;
          this.notifyStatus(false);
        }
      });

      // Poll until healthy (max 10 seconds)
      const startTime = Date.now();
      while (Date.now() - startTime < 10000) {
        if (this.process !== proc) {
          this.outputChannel.appendLine('[Daemon Error] Daemon process terminated unexpectedly before ready.');
          if (!this.lastError) {
            this.lastError = this.describeFailure('Daemon process exited before it was ready.');
          }
          this.isStarting = false;
          return false;
        }
        await new Promise((r) => setTimeout(r, 400));
        const ok = await this.checkHealth(this.currentPort);
        if (ok) {
          this.lastError = null;
          this.outputChannel.appendLine(`[Daemon] Verified running at ${this.getBaseUrl()}`);
          this.isStarting = false;
          this.notifyStatus(true);
          return true;
        }
      }

      this.lastError = this.describeFailure('Server health check timed out.');
      this.outputChannel.appendLine('[Daemon Warning] Server health check timed out.');
      this.isStarting = false;
      return false;
    } catch (err: any) {
      this.lastError = err.message;
      this.outputChannel.appendLine(`[Daemon Error] Failed to spawn process: ${err.message}`);
      this.isStarting = false;
      this.notifyStatus(false, err.message);
      return false;
    }
  }

  /**
   * Stops the running server daemon.
   */
  public stopServer() {
    if (this.process) {
      this.outputChannel.appendLine('[Daemon] Terminating process...');
      this.process.kill('SIGTERM');
      this.process = null;
      this.notifyStatus(false);
    }
  }

  /**
   * Restarts the server daemon.
   */
  public async restartServer(): Promise<boolean> {
    this.stopServer();
    await new Promise((r) => setTimeout(r, 600));
    return this.startServer();
  }

  private notifyStatus(isRunning: boolean, error?: string) {
    this.onStatusChangeEmitter.fire({
      isRunning,
      port: this.currentPort,
      url: this.getBaseUrl(),
      error,
    });
  }

  public dispose() {
    this.stopServer();
    this.outputChannel.dispose();
    this.onStatusChangeEmitter.dispose();
  }
}

