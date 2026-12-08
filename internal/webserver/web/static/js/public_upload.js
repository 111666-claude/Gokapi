function createUploadBox() {

    fileInput.addEventListener('change', () => {
        Array.from(fileInput.files).forEach(file => {

            if (file.size > MAX_FILE_SIZE) {
                document.getElementById('span-modal-error').innerText =
                    `The file "${file.name}" exceeds the maximum allowed size of ${formatSize(MAX_FILE_SIZE)}.`;
                errorModal.show();
                return;
            }
            const uuid = getUuid();

            const item = document.createElement('div');
            item.className = 'pu-file-item';
            item.dataset.uuid = uuid;

            const name = document.createElement('span');
            name.textContent = file.name;
            name.className = 'file-name';

            const progressText = document.createElement('span');
            progressText.className = 'upload-status';
            progressText.textContent = 'Ready';

            const progressBar = document.createElement('progress');
            progressBar.className = 'upload-progress';

            if (file.size == 0) {
                progressBar.max = 1;
            } else {
                progressBar.max = file.size;
            }
            progressBar.value = 0;

            const size = document.createElement('span');
            size.className = 'file-size';
            size.textContent = formatSize(file.size);

            const removeBtn = document.createElement('button');
            removeBtn.type = 'button';
            removeBtn.title = 'Remove';
            removeBtn.className = 'btn btn-sm btn-link text-light p-0';
            removeBtn.innerHTML = '<i class="bi bi-x-circle"></i>';
            removeBtn.onclick = async () => {
                filesMap.get(uuid).removed = true;
                filesMap.get(uuid).status = 'removed';
                const entry = filesMap.get(uuid);

                // If currently uploading, abort
                if (entry.controller) {
                    entry.controller.abort();
                }
                item.remove();
                updateUploadButtonState();

                if (entry.serverUuid) {
                    try {
                        await unreserve(entry.serverUuid);
                    } catch (e) {
                        console.error("Unreserve failed", e);
                    }
                }
            };

            item.append(name, progressText, progressBar, size, removeBtn);
            fileList.appendChild(item);

            filesMap.set(uuid, {
                uuid,
                file,
                removed: false,
                status: 'pending',
                controller: new AbortController(),
                lastSpeed: "",
                elements: {
                    progressBar,
                    progressText,
                    removeBtn,
                    item
                }
            });
            updateUploadButtonState();
        });
        // Allow re-selecting same files
        fileInput.value = '';
    });



    // --- Drag and Drop Functionality ---

    // Prevent default behaviors for drag events
    ['dragenter', 'dragover', 'dragleave', 'drop'].forEach(eventName => {
        uploadBox.addEventListener(eventName, (e) => {
            e.preventDefault();
            e.stopPropagation();
        }, false);
    });

    // Highlight box when dragging over
    ['dragenter', 'dragover'].forEach(eventName => {
        uploadBox.addEventListener(eventName, () => uploadBox.classList.add('highlight'), false);
    });

    ['dragleave', 'drop'].forEach(eventName => {
        uploadBox.addEventListener(eventName, () => uploadBox.classList.remove('highlight'), false);
    });

    // Handle dropped files
    uploadBox.addEventListener('drop', (e) => {
        const dt = e.dataTransfer;
        const files = dt.files;
        handleFiles(files);
    });

    // --- Paste Functionality ---

    window.addEventListener('paste', (e) => {
        const items = e.clipboardData.items;
        const files = [];

        for (let i = 0; i < items.length; i++) {
            // Handle Files (Images, etc)
            if (items[i].kind === 'file') {
                files.push(items[i].getAsFile());
            }
            // Handle Text pastes (converts text to a .txt file)
            else if (items[i].kind === 'string' && items[i].type === 'text/plain') {
                items[i].getAsString((text) => {
                    const blob = new Blob([text], {
                        type: 'text/plain'
                    });
                    const file = new File([blob], "pasted-text.txt", {
                        type: 'text/plain'
                    });
                    handleFiles([file]);
                });
            }
        }

        if (files.length > 0) {
            handleFiles(files);
        }
    });

}


function setUnload() {
    // Confirm before closing tab
    window.addEventListener('beforeunload', (e) => {
        const uploading = Array.from(filesMap.values()).some(f => !f.removed);
        if (uploading) {
            e.preventDefault();
            e.returnValue = '';
        }
    });

    // Attempt unreserve on actual exit
    window.addEventListener('unload', () => {
        for (const entry of filesMap.values()) {
            if (!entry.removed && entry.serverUuid) {
                unreserve(entry.serverUuid);
            }
        }
    });
}

function handleFiles(files) {
    const dataTransfer = new DataTransfer();
    Array.from(files).forEach(file => dataTransfer.items.add(file));
    fileInput.files = dataTransfer.files;
    fileInput.dispatchEvent(new Event('change'));
}

function updateUploadButtonState() {
    const btn = document.getElementById("uploadbutton");
    const pendingFiles = Array.from(filesMap.values()).filter(entry =>
        !entry.removed && entry.status === 'pending'
    );

    btn.disabled = isUploadInProgress || pendingFiles.length === 0;
}


function showModal(modalCode) {
    let message = "";
    switch (modalCode) {

        case "alluploaded":
            new bootstrap.Modal(document.getElementById('allUploadedModal'), {
                keyboard: false,
                backdrop: "static"
            }).show();
            return;

        case "maxfiles":
            if (maxFilesRemaining == 1) {
                message = "Too many files are selected for upload. Please only select 1 file.";
            } else {
                message = "Too many files are selected for upload. Please only select " + maxFilesRemaining + " files or fewer.";
            }
            break;

        case "maxfilesdynamic":
            message = "Some files could not be uploaded because the server rejected the request. This likely occurred because another user was uploading files at the same time and the maximum file limit was reached.";
            break;

        case "expired":
            message = "The upload request exceeded the permitted time limit, and uploading additional files is no longer possible.";
            break;
    }
    document.getElementById('span-modal-error').innerText = message;
    errorModal.show();
}

function formatSize(bytes) {
    const units = ['B', 'KB', 'MB', 'GB'];
    let i = 0;
    while (bytes >= 1024 && i < units.length - 1) {
        bytes /= 1024;
        i++;
    }
    return bytes.toFixed(1) + ' ' + units[i];
}


async function withRetry(fn, {
    retries = 3,
    retryDelay = 3000,
    onRetry,
    onWait,
    signal
} = {}) {
    let lastError;
    let attempt = 1;
    const startTime = Date.now();
    const MAX_WAIT_TIME = 60000; // 60 seconds

    while (attempt <= retries) {
        if (signal && signal.aborted) throw new Error("Cancelled");

        try {
            return await fn();
        } catch (err) {
            lastError = err;

            if (err.message === "Cancelled" || (signal && signal.aborted)) throw err;

            // Handle Rate Limiting (429)
            if (err.status === 429) {
                const elapsed = Date.now() - startTime;
                if (elapsed < MAX_WAIT_TIME) {
                    if (onWait) onWait();
                    await new Promise(r => setTimeout(r, 5000));
                    continue; // "continue" doesn't increment 'attempt', so it retries indefinitely for 60s
                }
            }

            // Standard Retry Logic
            if (onRetry && attempt < retries) {
                onRetry(attempt, err);
            }

            if (err.status === 400 || err.status === 401) throw err;

            if (attempt < retries) {
                attempt++;
                await new Promise(r => setTimeout(r, retryDelay));
            } else {
                break;
            }
        }
    }
    throw lastError;
}

function getQueuedFileCount() {
    let count = 0;
    for (const entry of filesMap.values()) {
        if (!entry.removed) count++;
    }
    return count;
}

async function initUpload() {
    const btn = document.getElementById("uploadbutton");
    isUploadInProgress = true;
    btn.disabled = true;

    try {
        await startUpload();
    } catch (e) {
        console.error(e);
    } finally {
        isUploadInProgress = false;
        updateUploadButtonState();
    }
}

async function startUpload() {
    if (!IS_UNLIMITED_FILES && getQueuedFileCount() > maxFilesRemaining) {
        showModal("maxfiles");
        return;
    }

    for (const entry of filesMap.values()) {
        if (entry.removed || entry.status !== 'pending') {
            continue;
        }
        const {
            file,
            uuid,
            elements
        } = entry;

        entry.status = 'uploading';

        // Reset UI state for (re)attempt
        elements.progressBar.style.display = "";
        elements.progressText.style.color = "";
        let lastSpeedText = "";

        try {
            elements.progressText.textContent = "Reserving...";
            const serverUuid = await reserveChunk(elements);
            entry.serverUuid = serverUuid;

            elements.removeBtn.innerHTML = '<i class="bi bi-stop-circle text-danger"></i>';
            elements.removeBtn.title = "Cancel Upload";

            let offset = 0;
            // do-while so that add chunk is run for 0byte files as well
            do {
                if (entry.controller.signal.aborted) return;
                const chunk = file.slice(offset, offset + CHUNK_SIZE);

                await withRetry(async () => {
                    return new Promise((resolve, reject) => {
                        const formData = new FormData();
                        formData.append("file", chunk);
                        formData.append("uuid", serverUuid);
                        formData.append("filesize", file.size);
                        formData.append("offset", offset);

                        const xhr = new XMLHttpRequest();
                        entry.xhr = xhr;
                        xhr.open("POST", UPLOAD_URL);
                        xhr.setRequestHeader("apikey", API_KEY);
                        xhr.setRequestHeader("fileRequestId", FILE_REQUEST_ID);

                        const startTime = Date.now();

                        // Listen for the cancel signal
                        const abortHandler = () => {
                            xhr.abort();
                            reject(new Error("Cancelled"));
                        };
                        entry.controller.signal.addEventListener('abort', abortHandler);

                        xhr.upload.onprogress = (event) => {
                            if (event.lengthComputable) {
                                const chunkOffset = offset + event.loaded;
                                const totalSize = file.size === 0 ? 1 : file.size;
                                const percent = Math.floor((chunkOffset / totalSize) * 100);

                                const duration = (Date.now() - startTime) / 1000;
                                if (duration > 0) {
                                    // Update the persistent lastSpeedText
                                    lastSpeedText = ` (${formatSize(event.loaded / duration)}/s)`;
                                }

                                elements.progressBar.value = chunkOffset;
                                elements.progressText.textContent = percent + "%" + lastSpeedText;
                            }
                        };

                        xhr.onload = async () => {
                            entry.controller.signal.removeEventListener('abort', abortHandler);
                            if (xhr.status >= 200 && xhr.status < 300) resolve();
                            else reject(await parseXhrError(xhr));
                        };

                        xhr.onerror = () => {
                            const err = new Error(`Server Error`);
                            err.status = xhr.status;
                            reject(err);
                        };

                        xhr.send(formData);
                    });
                }, {
                    signal: entry.controller.signal,
                    onWait: () => {
                        elements.progressText.textContent = "Waiting for upload slot...";
                    },
                    onRetry: (a, e) => {
                        elements.progressText.textContent = `Retry ${a}/3: ${e.message}${lastSpeedText}`;
                    }
                });

                offset += chunk.size;
            } while (offset < file.size);

            const completeData = await finaliseUpload(file, serverUuid, elements);

            entry.status = 'completed';
            elements.progressText.textContent = "Completed";
            elements.item.style.opacity = "0.6";
            elements.removeBtn.remove(); // Remove button only on success

            addReceiptCard(file.name, completeData);

            filesMap.get(uuid).removed = true;
            maxFilesRemaining--;

            if (maxFilesRemaining === 0) showModal("alluploaded");

        } catch (err) {
            if (err.message === "Cancelled" || entry.controller.signal.aborted) {
                entry.status = 'pending';
                return;
            }

            entry.status = 'error';
            elements.progressText.textContent = err.message || "Upload failed";
            elements.progressText.style.color = "#ff6b6b";
            elements.progressBar.style.display = "none";

            elements.removeBtn.innerHTML = '<i class="bi bi-trash"></i>';
            elements.removeBtn.title = "Remove from list";
        }
    }
}

async function parseXhrError(xhr) {
    // Wrap the XHR data into a format that parseErrorResponse expects
    const mockResponse = {
        ok: false,
        status: xhr.status,
        text: async () => xhr.responseText || `HTTP ${xhr.status}`
    };

    return await parseErrorResponse(mockResponse);
}

async function parseErrorResponse(response) {
    const text = await response.text();
    let data = null;
    try {
        data = JSON.parse(text);
    } catch {
        /* not JSON */
    }
    if (data && data.Result === "error") {
        let message;
        switch (data.ErrorCode) {
            case 9:
                message = "File size limit exceeded";
                break;
            case 14:
                message = "Upload request has expired";
                showModal("expired");
                break;
            case 15:
                message = "Maximum file count reached";
                showModal("maxfilesdynamic");
                break;
            case 16:
                message = "Too many requests, please try again later";
                break;
            default:
                message = data.ErrorMessage || "Unknown upload error";
        }
        const err = new Error(message);
        err.status = response.status;
        err.code = data.ErrorCode;
        err.raw = data;
        return err;
    }
    // Fallback: plain text / non-JSON error
    const err = new Error(text || `HTTP ${response.status}`);
    err.status = response.status;
    return err;
}

async function reserveChunk(elements) {
    return withRetry(async () => {
        const response = await fetch(RESERVE_URL, {
            method: "POST",
            headers: {
                id: FILE_REQUEST_ID,
                apikey: API_KEY
            }
        });
        if (!response.ok) {
            throw await parseErrorResponse(response);
        }
        const data = await response.json();
        if (!data.Uuid) throw new Error("Invalid reserve response");
        return data.Uuid;
    }, {
        onRetry: (a, e) => {
            elements.progressText.textContent = `Retry ${a}/3: ${e.message}`;
        }
    });
}

async function finaliseUpload(file, uuid, elements) {
    return await withRetry(async () => {
        const response = await fetch(COMPLETE_URL, {
            method: "POST",
            headers: {
                uuid,
                fileRequestId: FILE_REQUEST_ID,
                filename: encodeFilename(file.name),
                filesize: file.size,
                nonblocking: true,
                contenttype: file.type || "application/octet-stream",
                apikey: API_KEY
            }
        });
        if (!response.ok) {
            throw await parseErrorResponse(response);
        }
        try {
            return await response.json();
        } catch (e) {
            // Older/non-JSON acknowledgement: no receipt to display inline.
            return null;
        }
    }, {
        onRetry: (a, e) => {
            elements.progressText.textContent = `Retry ${a}/3: ${e.message}`;
        }
    });
}

// Renders the opaque per-submission receipt returned by the completion call.
// The receipt is the uploader's only proof and can be used on the receipt
// status page; it never grants access to the owner's file list.
function addReceiptCard(fileName, data) {
    if (!data || !data.Receipt) return;
    const container = document.getElementById('receiptList');
    if (!container) return;

    const card = document.createElement('div');
    card.className = 'receipt-card card bg-dark text-white border-success mb-2';
    card.dataset.receipt = data.Receipt;

    const body = document.createElement('div');
    body.className = 'card-body py-2 px-3';

    const headerRow = document.createElement('div');
    headerRow.className = 'd-flex align-items-center justify-content-between gap-2 flex-wrap';

    const title = document.createElement('span');
    title.className = 'fw-semibold text-start';
    title.textContent = 'Receipt for "' + fileName + '"';

    const statusBadge = document.createElement('span');
    const isCompleted = data.Status === 'completed';
    statusBadge.className = 'badge receipt-status ' + (isCompleted ? 'bg-success' : 'bg-warning text-dark');
    statusBadge.textContent = isCompleted ? 'Completed' : 'Finalising…';

    headerRow.append(title, statusBadge);

    const tokenRow = document.createElement('div');
    tokenRow.className = 'input-group input-group-sm mt-2';
    const tokenInput = document.createElement('input');
    tokenInput.type = 'text';
    tokenInput.className = 'form-control font-monospace';
    tokenInput.readOnly = true;
    tokenInput.value = data.Receipt;
    tokenInput.setAttribute('aria-label', 'Submission receipt token');
    const copyBtn = document.createElement('button');
    copyBtn.type = 'button';
    copyBtn.className = 'btn btn-outline-light';
    copyBtn.textContent = 'Copy';
    copyBtn.onclick = async () => {
        try {
            await navigator.clipboard.writeText(data.Receipt);
        } catch (e) {
            tokenInput.select();
            document.execCommand('copy');
        }
        copyBtn.textContent = 'Copied';
        setTimeout(() => { copyBtn.textContent = 'Copy'; }, 1500);
    };
    tokenRow.append(tokenInput, copyBtn);

    const linkRow = document.createElement('div');
    linkRow.className = 'mt-2 small';
    const link = document.createElement('a');
    link.className = 'link-light';
    link.href = './receipt?r=' + encodeURIComponent(data.Receipt);
    link.target = '_blank';
    link.rel = 'noopener noreferrer';
    link.textContent = 'Open receipt status page';
    linkRow.appendChild(link);

    const note = document.createElement('p');
    note.className = 'text-white-50 mb-0 mt-1 small text-start';
    note.textContent = 'Save this receipt: it only checks this one submission and does not give access to the file list or other uploads.';

    body.append(headerRow, tokenRow, linkRow, note);
    card.appendChild(body);
    container.appendChild(card);

    if (!isCompleted) {
        pollReceiptStatus(data.Receipt, statusBadge);
    }
}

// Polls the receipt status endpoint after a non-blocking completion until the
// submission reaches a terminal state.
async function pollReceiptStatus(token, badge) {
    const maxAttempts = 45; // ~90 seconds
    for (let attempts = 0; attempts < maxAttempts; attempts++) {
        await new Promise(resolve => setTimeout(resolve, 2000));
        try {
            const response = await fetch('./api/uploadrequest/receipt', {
                method: 'GET',
                headers: { 'receipt': token },
                cache: 'no-store'
            });
            if (response.status === 404) {
                badge.className = 'badge receipt-status bg-danger';
                badge.textContent = 'Invalid or revoked';
                return;
            }
            if (!response.ok) continue;
            const data = await response.json();
            if (data.Status === 'completed') {
                badge.className = 'badge receipt-status bg-success';
                badge.textContent = 'Completed';
                return;
            }
            if (data.Status === 'failed') {
                badge.className = 'badge receipt-status bg-danger';
                badge.textContent = 'Failed';
                return;
            }
            if (data.Status === 'expired') {
                badge.className = 'badge receipt-status bg-secondary';
                badge.textContent = 'Expired';
                return;
            }
        } catch (e) {
            // Network hiccup: keep polling.
        }
    }
    badge.className = 'badge receipt-status bg-warning text-dark';
    badge.textContent = 'Use receipt page';
}

function encodeFilename(name) {
    return "base64:" + Base64.encode(name);
}



async function unreserve(uuid) {
    if (!uuid) return;
    try {
        await fetch(UNRESERVE_URL, {
            method: "POST",
            headers: {
                uuid: uuid,
                apikey: API_KEY,
                id: FILE_REQUEST_ID
            },
            keepalive: true // Crucial for calls during page unload
        });
    } catch (e) {
        console.error("Unreserve failed", e);
    }
}
