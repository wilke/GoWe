// GoWe UI JavaScript

// GOWE_BASE_PATH comes from the layout template's gowe-base-path meta
// element (empty string when the server is root-mounted) so this static
// asset's own fetch() calls land under a reverse-proxy prefix too — a
// root-absolute fetch('/api/...') resolves against the browser's origin
// root, which a path-preserving proxy that only forwards "<base>/*" never
// routes to this server. See internal/ui/templates.go's "layout" template
// and #250.
//
// The pages' Content-Security-Policy refuses inline scripts and inline
// event handler attributes: page behaviour lives in this file, wired to
// data-* attributes of the templates (see the delegated listeners below).
const GOWE_BASE_PATH = (function() {
  const meta = document.querySelector('meta[name="gowe-base-path"]');
  return meta ? meta.getAttribute('content') : '';
})();

// el creates an element with the given classes and text. Text is set with
// textContent, so it is never parsed as HTML.
function el(tag, className, text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined) node.textContent = text;
  return node;
}

// Toast notification system
const Toast = {
  container: null,

  init() {
    this.container = document.createElement('div');
    this.container.id = 'toast-container';
    this.container.className = 'fixed top-4 right-4 z-50 space-y-2';
    document.body.appendChild(this.container);
  },

  show(message, type = 'info', duration = 5000) {
    if (!this.container) this.init();

    const toast = document.createElement('div');
    toast.className = `toast ${type}`;
    
    const wrapper = document.createElement('div');
    wrapper.className = 'flex items-center';
    
    const messageSpan = document.createElement('span');
    messageSpan.textContent = message;
    
    const closeButton = document.createElement('button');
    closeButton.className = 'ml-4 text-gray-400 hover:text-gray-600';
    closeButton.textContent = '×';
    closeButton.addEventListener('click', function() {
      this.parentElement.parentElement.remove();
    });
    
    wrapper.appendChild(messageSpan);
    wrapper.appendChild(closeButton);
    toast.appendChild(wrapper);

    this.container.appendChild(toast);

    // Trigger animation
    requestAnimationFrame(() => {
      toast.classList.add('show');
    });

    // Auto-remove after duration
    if (duration > 0) {
      setTimeout(() => {
        toast.classList.remove('show');
        setTimeout(() => toast.remove(), 300);
      }, duration);
    }
  },

  success(message, duration) {
    this.show(message, 'success', duration);
  },

  error(message, duration) {
    this.show(message, 'error', duration);
  },

  info(message, duration) {
    this.show(message, 'info', duration);
  }
};

// HTMX event handlers
document.addEventListener('DOMContentLoaded', function() {
  // Initialize toast container
  Toast.init();

  // Handle HTMX errors
  document.body.addEventListener('htmx:responseError', function(event) {
    Toast.error('Request failed. Please try again.');
  });

  // Handle HTMX swap errors
  document.body.addEventListener('htmx:swapError', function(event) {
    Toast.error('Failed to update page.');
  });

  // Show success toast after successful delete
  document.body.addEventListener('htmx:afterSwap', function(event) {
    const trigger = event.detail.requestConfig.triggeringEvent;
    if (trigger && trigger.target && trigger.target.hasAttribute('hx-delete')) {
      Toast.success('Item deleted successfully.');
    }
  });

  // Confirm dialogs for dangerous actions
  document.body.addEventListener('htmx:confirm', function(event) {
    if (event.detail.question) {
      event.preventDefault();
      if (confirm(event.detail.question)) {
        event.detail.issueRequest();
      }
    }
  });

  document.querySelectorAll('form[data-workflow-form]').forEach(initWorkflowForm);
  mountDags();
  // The submission page replaces its content every few seconds (hx-select).
  document.body.addEventListener('htmx:afterSettle', mountDags);
});

// Delegated listeners for the templates' data-* attributes.
document.addEventListener('click', function(event) {
  const picker = event.target.closest('[data-file-picker]');
  if (picker) {
    const options = picker.dataset.pickerMode ? { mode: picker.dataset.pickerMode } : undefined;
    FilePicker.open(picker.dataset.filePicker, picker.dataset.pickerPath, options);
    return;
  }
  const creator = event.target.closest('[data-folder-create]');
  if (creator) {
    FolderCreator.create(creator.dataset.folderCreate, creator.dataset.folderBase);
    return;
  }
  const toggle = event.target.closest('[data-toggle-hidden]');
  if (toggle) {
    const row = document.getElementById(toggle.dataset.toggleHidden);
    if (row) row.classList.toggle('hidden');
    return;
  }
  const link = event.target.closest('[data-href]');
  if (link) {
    window.location = link.dataset.href;
  }
});

document.addEventListener('change', function(event) {
  const select = event.target.closest('[data-navigate-prefix]');
  if (select && select.value) {
    window.location.href = select.dataset.navigatePrefix + encodeURIComponent(select.value);
  }
});

document.addEventListener('submit', function(event) {
  const form = event.target;
  if (form.dataset && form.dataset.confirm && !confirm(form.dataset.confirm)) {
    event.preventDefault();
  }
});

// mountDags mounts the workflow graph on every element carrying
// data-dag-steps (and, on a submission page, data-dag-tasks) that has none yet.
function mountDags() {
  if (typeof Vue === 'undefined' || typeof DagEditor === 'undefined') return;
  document.querySelectorAll('[data-dag-steps]').forEach(function(node) {
    if (node.__vue_app__) return;
    const steps = JSON.parse(node.dataset.dagSteps);
    const tasks = node.dataset.dagTasks !== undefined ? JSON.parse(node.dataset.dagTasks) : undefined;
    const app = Vue.createApp({
      components: { DagEditor: DagEditor },
      data: function() {
        return { steps: steps, tasks: tasks };
      },
      template: '<DagEditor :steps="steps" :tasks="tasks" :readonly="true" />'
    });
    app.mount(node);
  });
}

// initWorkflowForm sends the create (POST) or edit (PUT) workflow form as
// JSON to its data-api-url and then opens the workflow page (data-redirect,
// followed by the new id when creating).
function initWorkflowForm(form) {
  const create = form.dataset.workflowForm === 'create';
  const btn = form.querySelector('button[type="submit"]');
  const label = btn.textContent;
  form.addEventListener('submit', async function(e) {
    e.preventDefault();
    btn.disabled = true;
    btn.textContent = create ? 'Creating...' : 'Saving...';

    const body = {
      name: document.getElementById('name').value,
      description: document.getElementById('description').value,
      cwl: document.getElementById('cwl').value
    };

    try {
      const resp = await fetch(form.dataset.apiUrl, {
        method: create ? 'POST' : 'PUT',
        headers: {'Content-Type': 'application/json'},
        body: JSON.stringify(body)
      });
      const data = await resp.json();
      if (create && resp.ok && data.data && data.data.id) {
        window.location.href = form.dataset.redirect + encodeURIComponent(data.data.id);
      } else if (!create && resp.ok) {
        window.location.href = form.dataset.redirect;
      } else {
        const msg = (data.error && data.error.message) || (create ? 'Failed to create workflow' : 'Failed to update workflow');
        Toast.error(msg);
        btn.disabled = false;
        btn.textContent = label;
      }
    } catch (err) {
      Toast.error('Request failed: ' + err.message);
      btn.disabled = false;
      btn.textContent = label;
    }
  });
}

// Submission state auto-refresh
function initSubmissionPolling(submissionId) {
  const container = document.getElementById('submission-container');
  if (!container) return;

  const state = container.dataset.state;
  if (state === 'COMPLETED' || state === 'FAILED' || state === 'CANCELLED') {
    return; // Don't poll for terminal states
  }

  // Use SSE for real-time updates if available
  if (typeof EventSource !== 'undefined') {
    const evtSource = new EventSource(`/api/v1/sse/submissions/${submissionId}`);

    evtSource.addEventListener('update', function(event) {
      const data = JSON.parse(event.data);
      updateSubmissionUI(data);
    });

    evtSource.addEventListener('complete', function(event) {
      evtSource.close();
      location.reload();
    });

    evtSource.onerror = function() {
      evtSource.close();
      // Fall back to polling
      setTimeout(() => location.reload(), 5000);
    };
  }
}

function updateSubmissionUI(submission) {
  // Update state badge
  const badge = document.querySelector('[data-state-badge]');
  if (badge) {
    badge.textContent = submission.state;
    badge.className = badge.className.replace(/badge-\w+/, `badge-${submission.state.toLowerCase()}`);
  }
}

// Form validation helpers
function validateForm(form) {
  const inputs = form.querySelectorAll('input[required], textarea[required], select[required]');
  let valid = true;

  inputs.forEach(input => {
    if (!input.value.trim()) {
      input.classList.add('border-red-500');
      valid = false;
    } else {
      input.classList.remove('border-red-500');
    }
  });

  return valid;
}

// CWL editor helpers
function formatCWL(textarea) {
  try {
    const value = textarea.value;
    // Basic YAML/JSON detection and formatting
    if (value.trim().startsWith('{')) {
      const parsed = JSON.parse(value);
      textarea.value = JSON.stringify(parsed, null, 2);
    }
  } catch (e) {
    // Ignore formatting errors
  }
}

// Utility functions
function copyToClipboard(text) {
  navigator.clipboard.writeText(text).then(() => {
    Toast.success('Copied to clipboard');
  }).catch(() => {
    Toast.error('Failed to copy');
  });
}

function formatBytes(bytes) {
  if (bytes === 0) return '0 Bytes';
  const k = 1024;
  const sizes = ['Bytes', 'KB', 'MB', 'GB'];
  const i = Math.floor(Math.log(bytes) / Math.log(k));
  return parseFloat((bytes / Math.pow(k, i)).toFixed(2)) + ' ' + sizes[i];
}

function formatDuration(seconds) {
  if (seconds < 60) return `${seconds}s`;
  if (seconds < 3600) return `${Math.floor(seconds / 60)}m ${seconds % 60}s`;
  const hours = Math.floor(seconds / 3600);
  const mins = Math.floor((seconds % 3600) / 60);
  return `${hours}h ${mins}m`;
}

// File Picker for workspace files
const FilePicker = {
  modal: null,
  currentPath: '',
  currentInputId: null,
  onSelect: null,

  init() {
    if (this.modal) return;

    const modal = el('div', 'fixed inset-0 z-50 hidden');
    modal.id = 'file-picker-modal';

    const backdrop = el('div', 'absolute inset-0 bg-black bg-opacity-50');
    backdrop.addEventListener('click', () => this.close());

    const panel = el('div', 'absolute inset-4 md:inset-10 lg:inset-20 bg-white rounded-lg shadow-xl flex flex-col');

    const header = el('div', 'px-4 py-3 border-b flex items-center justify-between');
    const closeButton = el('button', 'text-gray-400 hover:text-gray-600 text-2xl', '×');
    closeButton.type = 'button';
    closeButton.addEventListener('click', () => this.close());
    header.append(el('h3', 'text-lg font-semibold', 'Select File from Workspace'), closeButton);

    const toolbar = el('div', 'px-4 py-2 bg-gray-50 border-b flex items-center space-x-2');
    const upButton = el('button', 'px-2 py-1 text-sm bg-gray-200 rounded hover:bg-gray-300', '↑ Up');
    upButton.type = 'button';
    upButton.addEventListener('click', () => this.goUp());
    const pathDisplay = el('span', 'text-sm text-gray-600 font-mono truncate');
    pathDisplay.id = 'file-picker-path';
    toolbar.append(upButton, pathDisplay);

    const content = el('div', 'flex-1 overflow-auto p-4');
    content.id = 'file-picker-content';
    content.append(el('div', 'text-gray-500 text-center py-8', 'Loading...'));

    const upload = el('div', 'px-4 py-3 border-t bg-gray-50');
    upload.id = 'file-picker-upload';
    const uploadRow = el('div', 'flex items-center space-x-2');
    const fileInput = el('input', 'text-sm');
    fileInput.type = 'file';
    fileInput.id = 'file-picker-upload-input';
    fileInput.addEventListener('change', () => this.uploadFile(fileInput));
    const status = el('span', 'text-sm text-gray-500');
    status.id = 'file-picker-upload-status';
    uploadRow.append(el('span', 'text-sm text-gray-600', 'Or upload a file:'), fileInput, status);
    upload.append(uploadRow);

    panel.append(header, toolbar, content, upload);
    modal.append(backdrop, panel);
    document.body.appendChild(modal);
    this.modal = modal;
  },

  open(inputId, initialPath, options) {
    this.init();
    this.currentInputId = inputId;
    this.currentPath = initialPath || '';
    this.mode = (options && options.mode) || 'file';
    // Update modal title based on mode
    const title = this.modal.querySelector('h3');
    if (title) {
      title.textContent = this.mode === 'folder' ? 'Select Workspace Folder' : 'Select File from Workspace';
    }
    // Show/hide upload section in folder mode
    const upload = document.getElementById('file-picker-upload');
    if (upload) {
      upload.style.display = this.mode === 'folder' ? 'none' : '';
    }
    this.modal.classList.remove('hidden');
    this.loadFolder(this.currentPath);
  },

  close() {
    if (this.modal) {
      this.modal.classList.add('hidden');
    }
  },

  async loadFolder(path) {
    const content = document.getElementById('file-picker-content');
    const pathDisplay = document.getElementById('file-picker-path');
    const showMessage = (className, text) => {
      content.replaceChildren(el('div', className + ' text-center py-8', text));
    };

    showMessage('text-gray-500', 'Loading...');

    console.log('FilePicker.loadFolder called with path:', path);

    try {
      const url = path ? `${GOWE_BASE_PATH}/api/workspace/ls?path=${encodeURIComponent(path)}` : `${GOWE_BASE_PATH}/api/workspace/ls`;
      console.log('FilePicker fetching URL:', url);
      const resp = await fetch(url);
      const data = await resp.json();

      if (data.error) {
        showMessage('text-red-500', String(data.error));
        return;
      }

      this.currentPath = data.path;
      pathDisplay.textContent = data.path;

      if (data.items.length === 0) {
        showMessage('text-gray-500', 'Empty folder');
        return;
      }

      // Sort: folders first, then files
      data.items.sort((a, b) => {
        if (a.isFolder && !b.isFolder) return -1;
        if (!a.isFolder && b.isFolder) return 1;
        return a.name.localeCompare(b.name);
      });

      const list = el('div', 'space-y-1');

      // In folder mode, show a "Select This Folder" button at the top
      if (this.mode === 'folder') {
        const current = data.path;
        const row = el('div', 'px-3 py-2 rounded bg-indigo-50 hover:bg-indigo-100 cursor-pointer flex items-center justify-between border border-indigo-200 mb-2');
        row.addEventListener('click', () => this.selectFile(current));
        row.append(el('span', 'text-indigo-700 font-medium', 'Select This Folder'), el('span', 'text-xs text-indigo-400', String(current)));
        list.append(row);
      }

      for (const item of data.items) {
        // In folder mode, skip non-folder items
        if (this.mode === 'folder' && !item.isFolder) continue;

        const icon = item.isFolder ? '📁' : '📄';
        const sizeStr = item.isFolder ? '' : ` (${GoWe.formatBytes(item.size)})`;
        const bgClass = item.isFolder ? 'hover:bg-gray-100' : 'hover:bg-blue-50 cursor-pointer';

        const row = el('div', `px-3 py-2 rounded ${bgClass} flex items-center justify-between`);
        row.addEventListener('click', item.isFolder
          ? () => this.loadFolder(item.path)
          : () => this.selectFile(item.path));
        row.append(el('span', '', `${icon} ${item.name}`), el('span', 'text-xs text-gray-400', `${item.type}${sizeStr}`));
        list.append(row);
      }
      content.replaceChildren(list);

    } catch (err) {
      showMessage('text-red-500', `Failed to load: ${err.message}`);
    }
  },

  goUp() {
    if (!this.currentPath) return;
    const parts = this.currentPath.split('/').filter(p => p);
    if (parts.length <= 2) return; // Don't go above /user/home
    parts.pop();
    this.loadFolder('/' + parts.join('/'));
  },

  selectFile(path) {
    if (this.currentInputId) {
      const input = document.getElementById(this.currentInputId);
      if (input) {
        input.value = path;
        // Trigger change event for any listeners
        input.dispatchEvent(new Event('change'));
      }
    }
    this.close();
    Toast.success(`Selected: ${path.split('/').pop()}`);
  },

  async uploadFile(fileInput) {
    const file = fileInput.files[0];
    if (!file) return;

    const status = document.getElementById('file-picker-upload-status');
    status.textContent = 'Uploading...';
    status.className = 'text-sm text-blue-500';

    const formData = new FormData();
    formData.append('file', file);
    formData.append('folder', this.currentPath);

    try {
      const resp = await fetch(`${GOWE_BASE_PATH}/api/workspace/upload`, {
        method: 'POST',
        body: formData
      });

      const data = await resp.json();

      if (data.error) {
        status.textContent = data.error;
        status.className = 'text-sm text-red-500';
        return;
      }

      status.textContent = 'Uploaded!';
      status.className = 'text-sm text-green-500';

      // Select the uploaded file
      this.selectFile(data.path);

      // Reset file input
      fileInput.value = '';

    } catch (err) {
      status.textContent = `Failed: ${err.message}`;
      status.className = 'text-sm text-red-500';
    }
  }
};

// Folder Creator for workspace directories
const FolderCreator = {
  async create(inputId, basePath) {
    const name = prompt('Enter new folder name:');
    if (!name || !name.trim()) return;

    const folderPath = (basePath || '') + '/' + name.trim();

    try {
      const resp = await fetch(`${GOWE_BASE_PATH}/api/workspace/create-folder`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ path: folderPath })
      });

      const data = await resp.json();

      if (data.error) {
        Toast.error('Failed to create folder: ' + data.error);
        return;
      }

      const input = document.getElementById(inputId);
      if (input) {
        input.value = data.path || folderPath;
        input.dispatchEvent(new Event('change'));
      }
      Toast.success('Created folder: ' + name.trim());

    } catch (err) {
      Toast.error('Failed to create folder: ' + err.message);
    }
  }
};

// Export for use in templates
window.GoWe = {
  Toast,
  validateForm,
  formatCWL,
  copyToClipboard,
  formatBytes,
  formatDuration,
  initSubmissionPolling,
  FilePicker,
  FolderCreator
};
