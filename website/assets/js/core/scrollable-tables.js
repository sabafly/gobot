// Toggle keyboard focusability on horizontally overflowing tables.
(function () {
  const FOCUSABLE_SELECTOR = [
    'a[href]',
    'button:not([disabled])',
    'input:not([disabled]):not([type="hidden"])',
    'select:not([disabled])',
    'textarea:not([disabled])',
    'summary',
    '[tabindex]:not([tabindex="-1"])',
    '[contenteditable="true"]'
  ].join(', ');

  const getFallbackLabel = () => {
    const lang = (document.documentElement.lang || '').toLowerCase();
    return lang.startsWith('en') ? 'Scrollable table' : '横スクロール可能な表';
  };

  const updateScrollableTables = () => {
    document.querySelectorAll('.gobot-table-scroll').forEach((wrapper) => {
      if (!wrapper.dataset.scrollLabel) {
        wrapper.dataset.scrollLabel = wrapper.getAttribute('aria-label') || getFallbackLabel();
      }

      if (wrapper.scrollWidth > wrapper.clientWidth) {
        wrapper.setAttribute('tabindex', '0');
        wrapper.setAttribute('role', 'region');
        wrapper.setAttribute('aria-label', wrapper.dataset.scrollLabel);
      } else {
        wrapper.removeAttribute('tabindex');
        wrapper.removeAttribute('role');
        wrapper.removeAttribute('aria-label');
      }
    });

    document.querySelectorAll('.content table').forEach((table) => {
      if (table.closest('.gobot-table-scroll, .hextra-code-block, .not-prose')) {
        return;
      }

      const overflows = table.scrollWidth > table.clientWidth;
      const hasFocusableDescendant = table.querySelector(FOCUSABLE_SELECTOR) !== null;

      if (overflows && !hasFocusableDescendant) {
        if (!table.hasAttribute('tabindex')) {
          table.dataset.gobotScrollTabindex = 'true';
        }
        table.setAttribute('tabindex', '0');
      } else if (table.dataset.gobotScrollTabindex === 'true') {
        table.removeAttribute('tabindex');
        delete table.dataset.gobotScrollTabindex;
      }
    });
  };

  document.addEventListener('DOMContentLoaded', () => {
    updateScrollableTables();

    let resizeRaf;
    window.addEventListener('resize', () => {
      if (resizeRaf) {
        cancelAnimationFrame(resizeRaf);
      }
      resizeRaf = requestAnimationFrame(updateScrollableTables);
    });
  });

  window.addEventListener('load', updateScrollableTables);
})();
